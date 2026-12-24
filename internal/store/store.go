// Package store owns the account tables and the derived note index in SQLite.
//
// The note index is disposable: every row in notes can be rebuilt from the
// note.md files by `notebook reindex`, so a lost database costs a rebuild, not
// content. Users, sessions and audit rows are not derived; they live in the
// same file because the service has exactly one database.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// Errors returned by this package. Callers use errors.Is.
var (
	// ErrDuplicate reports a conflict with a UNIQUE or PRIMARY KEY constraint.
	// CreateUser returns it for a duplicate username; the HTTP layer maps it to
	// 409.
	ErrDuplicate = errors.New("store: duplicate")

	// ErrNotFound reports that a requested row does not exist. Errors also wrap
	// sql.ErrNoRows where a single row was expected, so either check works.
	ErrNotFound = errors.New("store: not found")
)

// schemaVersion is the PRAGMA user_version this binary expects. Bump it and
// append a migration step when the schema changes.
const schemaVersion = 7

// timeLayout is the on-disk timestamp format: RFC3339 in UTC, second
// precision. Fixed-width text timestamps sort lexicographically exactly like
// the instants they encode, which list and queue queries rely on.
const timeLayout = time.RFC3339

// migrations holds one step per schema version, in order. Every statement is
// idempotent so a crash between two statements can be repaired by rerunning.
var migrations = [][]string{
	// v1 — the schema from spec §6.
	{
		`CREATE TABLE IF NOT EXISTS users (
			id            TEXT PRIMARY KEY,
			username      TEXT NOT NULL UNIQUE,
			pass_hash     TEXT NOT NULL,
			role          TEXT NOT NULL DEFAULT 'user' CHECK (role IN ('user', 'admin')),
			disabled      INTEGER NOT NULL DEFAULT 0 CHECK (disabled IN (0, 1)),
			created_at    TEXT NOT NULL,
			last_login_at TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS sessions (
			id         TEXT PRIMARY KEY,
			user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			created_at TEXT NOT NULL,
			expires_at TEXT NOT NULL,
			ua         TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions(expires_at)`,
		// audit_log deliberately has no foreign keys: an audit trail must
		// outlive the account it mentions.
		`CREATE TABLE IF NOT EXISTS audit_log (
			id        TEXT PRIMARY KEY,
			actor_id  TEXT NOT NULL,
			action    TEXT NOT NULL,
			target_id TEXT NOT NULL,
			at        TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_at ON audit_log(at DESC)`,
		// notes is the derived index over note.md. It carries every column the
		// render worker and list/search need so later tasks add accessors, not
		// schema changes. It has no foreign key to users because it is rebuilt
		// from disk and the index must be loadable even while an account is
		// being repaired; ownership is enforced from the front-matter owner.
		`CREATE TABLE IF NOT EXISTS notes (
			id                TEXT PRIMARY KEY,
			user_id           TEXT NOT NULL,
			title             TEXT NOT NULL DEFAULT '',
			created_at        TEXT NOT NULL,
			updated_at        TEXT NOT NULL,
			revision          INTEGER NOT NULL DEFAULT 0,
			body_text         TEXT NOT NULL DEFAULT '',
			rendered_revision INTEGER,
			render_status     TEXT NOT NULL DEFAULT 'queued' CHECK (render_status IN ('queued', 'rendering', 'ready', 'failed')),
			render_error      TEXT,
			-- Every time column in this schema is UTC RFC3339 text, including
			-- these two (spec §6's INTEGER shorthand loses to the plan's
			-- uniform rule). Fixed-width UTC timestamps sort lexicographically,
			-- so ORDER BY updated_at DESC and the render queue's
			-- ORDER BY updated_at are correct without parsing.
			render_started_at TEXT,
			deleted_at        TEXT,
			size_bytes        INTEGER NOT NULL DEFAULT 0,
			has_mermaid       INTEGER NOT NULL DEFAULT 0 CHECK (has_mermaid IN (0, 1))
		)`,
		`CREATE INDEX IF NOT EXISTS idx_notes_user_updated ON notes(user_id, updated_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_notes_render ON notes(render_status, updated_at)`,
	},
	// v2 — long-lived API tokens. Only the hash is stored; prefix is the
	// readable stub the account page lists, and revoked_at keeps a revocation
	// auditable instead of deleting the row.
	{
		`CREATE TABLE IF NOT EXISTS api_tokens (
			id           TEXT PRIMARY KEY,
			user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			name         TEXT NOT NULL,
			token_hash   TEXT NOT NULL UNIQUE,
			prefix       TEXT NOT NULL,
			created_at   TEXT NOT NULL,
			last_used_at TEXT,
			revoked_at   TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_api_tokens_user ON api_tokens(user_id)`,
	},
	// v3 — short-lived share links. user_id cascades so deleting an account
	// takes its capability URLs with it; note_id has no foreign key because the
	// notes table is a rebuilt index, so the note's own deleted_at is the
	// authority (the resolver re-checks it on every request).
	{
		`CREATE TABLE IF NOT EXISTS share_links (
			id         TEXT PRIMARY KEY,
			user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			note_id    TEXT NOT NULL,
			token_hash TEXT NOT NULL UNIQUE,
			created_at TEXT NOT NULL,
			expires_at TEXT NOT NULL,
			revoked_at TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_share_links_note ON share_links(user_id, note_id)`,
		`CREATE INDEX IF NOT EXISTS idx_share_links_expires ON share_links(expires_at)`,
	},
	// v4 — per-account tag catalog and the derived note-tag index. tags is
	// durable account data; note_tags is rebuilt from note.md like notes. The
	// composite foreign key keeps a relation's owner in step with its tag and
	// cascades when either the tag or the indexed note disappears.
	{
		`CREATE TABLE IF NOT EXISTS tags (
			id       TEXT PRIMARY KEY,
			user_id  TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			name     TEXT NOT NULL,
			name_key TEXT NOT NULL,
			UNIQUE (user_id, name_key),
			UNIQUE (id, user_id)
		)`,
		`CREATE TABLE IF NOT EXISTS note_tags (
			user_id TEXT NOT NULL,
			note_id TEXT NOT NULL REFERENCES notes(id) ON DELETE CASCADE,
			tag_id  TEXT NOT NULL,
			PRIMARY KEY (user_id, tag_id, note_id),
			FOREIGN KEY (tag_id, user_id) REFERENCES tags(id, user_id) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_note_tags_note ON note_tags(note_id)`,
	},
	// v5 — artifacts published before the current-note marker must be
	// republished. Queue every live note that may already have an artifact
	// (including a failed render that left an older page on disk); deleted
	// notes and failures that never produced a page stay as they are. The
	// WHERE clause is a no-op after the first run, so rerunning is safe.
	{
		`UPDATE notes
		SET render_status = 'queued',
			rendered_revision = NULL,
			render_started_at = NULL,
			render_error = NULL
		WHERE deleted_at IS NULL
		  AND (rendered_revision IS NOT NULL OR render_status = 'ready')`,
	},
	// v6 — tag collection links. Only the token hash is stored; expires_at is
	// NULL for a long-lived link. The account and tag composite foreign key
	// cascades, so deleting either a tag or an account takes its links with it.
	{
		`CREATE TABLE IF NOT EXISTS tag_share_links (
			id         TEXT PRIMARY KEY,
			user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			tag_id     TEXT NOT NULL,
			token_hash TEXT NOT NULL UNIQUE,
			created_at TEXT NOT NULL,
			expires_at TEXT,
			revoked_at TEXT,
			FOREIGN KEY (tag_id, user_id) REFERENCES tags(id, user_id) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_tag_share_links_tag ON tag_share_links(user_id, tag_id)`,
		`CREATE INDEX IF NOT EXISTS idx_tag_share_links_expires ON tag_share_links(expires_at)`,
	},
	// v7 — service settings. The upload policy lives under the key "upload";
	// the JSON shape is owned by internal/upload.
	{
		`CREATE TABLE IF NOT EXISTS settings (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
	},
}

// DB is the service database handle. It embeds *sql.DB so callers can use the
// usual Query/QueryRow/Begin methods, and adds an Exec that takes a context.
type DB struct {
	*sql.DB
}

// Open opens (and creates) the SQLite database at path, which is a filesystem
// path (use ":memory:" for a private in-memory database).
//
// The connection pool is capped at one connection on purpose: SQLite admits a
// single writer, and this service is a single-writer application. One
// connection removes SQLITE_BUSY between pool members, makes the
// per-connection pragmas unambiguous, and is required for :memory: to mean one
// database. Queries are short and the render worker is a single goroutine, so
// serializing them costs nothing measurable.
func Open(path string) (*DB, error) {
	if path == "" {
		return nil, errors.New("store: empty database path")
	}
	dsn, err := dataSourceName(path)
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	if err := sqlDB.Ping(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	return &DB{DB: sqlDB}, nil
}

// OpenReadOnly opens an existing database for reading only. The file must
// already exist: nothing is created, and query_only makes any accidental write
// fail instead of silently succeeding. A dry run uses it so inspecting a data
// directory cannot change that directory.
func OpenReadOnly(path string) (*DB, error) {
	if path == "" {
		return nil, errors.New("store: empty database path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("store: open read-only %s: %w", path, err)
	}
	if _, err := os.Stat(abs); err != nil {
		return nil, fmt.Errorf("store: open read-only %s: %w", path, err)
	}
	// mode=ro must be the first parameter; WAL is deliberately absent because a
	// read-only connection cannot switch the journal mode.
	q := url.Values{}
	q.Set("mode", "ro")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "query_only(1)")
	dsn := (&url.URL{Scheme: "file", Path: abs, RawQuery: q.Encode()}).String()
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open read-only %s: %w", path, err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	if err := sqlDB.Ping(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("store: open read-only %s: %w", path, err)
	}
	return &DB{DB: sqlDB}, nil
}

// dataSourceName builds a sqlite URI with the pragmas the service depends on.
// busy_timeout lets a blocked writer wait instead of failing immediately;
// journal_mode=WAL keeps readers from blocking the writer; foreign_keys turns
// on enforcement (SQLite defaults it off).
const dsnPragmas = "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"

func dataSourceName(path string) (string, error) {
	if path == ":memory:" {
		return path + "?" + dsnPragmas, nil
	}
	// Resolve relative paths first: url.URL would render "data/notebook.db" as
	// file://data/notebook.db, where "data" is the URI host, and sqlite fails
	// with a misleading "out of memory" error. With an absolute path the URI is
	// file:///…/data/notebook.db and the path is unambiguous.
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	// url.URL percent-escapes the filesystem path (spaces, '?', '#') and the
	// sqlite URI parser decodes it again. Concatenating the query onto a raw
	// path would corrupt such a data directory.
	return (&url.URL{Scheme: "file", Path: abs, RawQuery: dsnPragmas}).String(), nil
}

// Exec runs a statement with arguments bound to ctx. It exists so callers hold
// a *store.DB and never reach for the context-free embedded Exec; the render
// worker and backup paths need it.
func (db *DB) Exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return db.DB.ExecContext(ctx, query, args...)
}

// Migrate brings the database to schemaVersion. It is safe to call on every
// start: the version lives in PRAGMA user_version and each step is
// transactional and idempotent, so a crash mid-migration is finished by the
// next call.
func (db *DB) Migrate() error {
	if db == nil || db.DB == nil {
		return errors.New("store: migrate on nil database")
	}
	ctx := context.Background()
	for {
		var version int
		if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return fmt.Errorf("store: read schema version: %w", err)
		}
		switch {
		case version < 0:
			return fmt.Errorf("store: database schema version %d is invalid", version)
		case version > schemaVersion:
			return fmt.Errorf("store: database schema v%d is newer than this binary supports (v%d)", version, schemaVersion)
		case version == schemaVersion:
			return nil
		}
		if err := db.applyMigration(ctx, version); err != nil {
			return err
		}
	}
}

// applyMigration runs every step from version to schemaVersion in one
// transaction. If another process migrated first, it commits nothing and the
// caller's loop re-reads the version.
func (db *DB) applyMigration(ctx context.Context, version int) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin migration v%d: %w", version+1, err)
	}
	defer tx.Rollback() // no-op after a successful Commit

	var current int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return fmt.Errorf("store: read schema version during migration: %w", err)
	}
	if current != version {
		return nil
	}

	for v := current; v < schemaVersion; v++ {
		for i, stmt := range migrations[v] {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("store: migration v%d statement %d: %w", v+1, i+1, err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return fmt.Errorf("store: set schema version %d: %w", schemaVersion, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit migration v%d: %w", schemaVersion, err)
	}
	return nil
}

// formatTime renders t in the on-disk format.
func formatTime(t time.Time) string {
	return t.UTC().Format(timeLayout)
}

// formatNullableTime renders the zero time as SQL NULL and anything else as
// the on-disk format.
func formatNullableTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return formatTime(t)
}

// parseTime reads the on-disk format back as UTC.
func parseTime(s string) (time.Time, error) {
	t, err := time.Parse(timeLayout, s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}
