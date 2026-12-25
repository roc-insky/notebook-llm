// Package store owns the account tables and the derived note index in
// PostgreSQL.
//
// The note index is disposable: every row in notes can be rebuilt from the
// note.md files by `notebook reindex`, so a lost database costs a rebuild, not
// content. Users, sessions and audit rows are not derived; they live in the
// same database because the service has exactly one database.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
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

// SchemaVersion is the schema version this binary expects. Bump it and append
// a migration step when the schema changes.
const SchemaVersion = 1

// migrations holds one step per schema version, in order. migrations[i]
// upgrades the schema from version i to version i+1.
var migrations = [][]string{
	// v1 — the whole schema. Every table, index and constraint is created in
	// one transaction by Migrate; a crash mid-migration rolls the whole step
	// back.
	{
		`CREATE TABLE IF NOT EXISTS users (
			id            TEXT PRIMARY KEY,
			username      TEXT NOT NULL UNIQUE,
			pass_hash     TEXT NOT NULL,
			role          TEXT NOT NULL DEFAULT 'user' CHECK (role IN ('user', 'admin')),
			disabled      BOOLEAN NOT NULL DEFAULT false,
			created_at    TIMESTAMPTZ NOT NULL,
			last_login_at TIMESTAMPTZ
		)`,
		`CREATE TABLE IF NOT EXISTS sessions (
			id         TEXT PRIMARY KEY,
			user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			created_at TIMESTAMPTZ NOT NULL,
			expires_at TIMESTAMPTZ NOT NULL,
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
			at        TIMESTAMPTZ NOT NULL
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
			created_at        TIMESTAMPTZ NOT NULL,
			updated_at        TIMESTAMPTZ NOT NULL,
			revision          INTEGER NOT NULL DEFAULT 0,
			body_text         TEXT NOT NULL DEFAULT '',
			rendered_revision INTEGER,
			render_status     TEXT NOT NULL DEFAULT 'queued' CHECK (render_status IN ('queued', 'rendering', 'ready', 'failed')),
			render_error      TEXT,
			render_started_at TIMESTAMPTZ,
			deleted_at        TIMESTAMPTZ,
			size_bytes        BIGINT NOT NULL DEFAULT 0,
			has_mermaid       BOOLEAN NOT NULL DEFAULT false,
			UNIQUE (id, user_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_notes_user_updated ON notes(user_id, updated_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_notes_render ON notes(render_status, updated_at)`,
		// Long-lived API tokens. Only the hash is stored; prefix is the
		// readable stub the account page lists, and revoked_at keeps a
		// revocation auditable instead of deleting the row.
		`CREATE TABLE IF NOT EXISTS api_tokens (
			id           TEXT PRIMARY KEY,
			user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			name         TEXT NOT NULL,
			token_hash   TEXT NOT NULL UNIQUE,
			prefix       TEXT NOT NULL,
			created_at   TIMESTAMPTZ NOT NULL,
			last_used_at TIMESTAMPTZ,
			revoked_at   TIMESTAMPTZ
		)`,
		`CREATE INDEX IF NOT EXISTS idx_api_tokens_user ON api_tokens(user_id)`,
		// Short-lived share links. user_id cascades so deleting an account
		// takes its capability URLs with it; note_id has no foreign key because
		// the notes table is a rebuilt index, so the note's own deleted_at is
		// the authority (the resolver re-checks it on every request).
		`CREATE TABLE IF NOT EXISTS share_links (
			id         TEXT PRIMARY KEY,
			user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			note_id    TEXT NOT NULL,
			token_hash TEXT NOT NULL UNIQUE,
			created_at TIMESTAMPTZ NOT NULL,
			expires_at TIMESTAMPTZ NOT NULL,
			revoked_at TIMESTAMPTZ
		)`,
		`CREATE INDEX IF NOT EXISTS idx_share_links_note ON share_links(user_id, note_id)`,
		`CREATE INDEX IF NOT EXISTS idx_share_links_expires ON share_links(expires_at)`,
		// Per-account tag catalog and note-tag relations. Both tables are
		// authoritative relational data: tags survive as account data and
		// note_tags holds the current tags for each note (note.md carries only
		// content; a tag-bearing write updates these rows atomically with the
		// note index row).
		// The composite foreign keys keep a relation's owner in step with its
		// tag and note; deleting a tag cascades its links, while deleting a
		// note with relations is refused (the caller deletes the relations
		// first).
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
			note_id TEXT NOT NULL,
			tag_id  TEXT NOT NULL,
			PRIMARY KEY (user_id, tag_id, note_id),
			FOREIGN KEY (tag_id, user_id) REFERENCES tags(id, user_id) ON DELETE CASCADE,
			FOREIGN KEY (note_id, user_id) REFERENCES notes(id, user_id) ON DELETE RESTRICT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_note_tags_note ON note_tags(note_id)`,
		// Tag collection links. Only the token hash is stored; expires_at is
		// NULL for a long-lived link. The account and tag composite foreign key
		// cascades, so deleting either a tag or an account takes its links with
		// it.
		`CREATE TABLE IF NOT EXISTS tag_share_links (
			id         TEXT PRIMARY KEY,
			user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			tag_id     TEXT NOT NULL,
			token_hash TEXT NOT NULL UNIQUE,
			created_at TIMESTAMPTZ NOT NULL,
			expires_at TIMESTAMPTZ,
			revoked_at TIMESTAMPTZ,
			FOREIGN KEY (tag_id, user_id) REFERENCES tags(id, user_id) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_tag_share_links_tag ON tag_share_links(user_id, tag_id)`,
		`CREATE INDEX IF NOT EXISTS idx_tag_share_links_expires ON tag_share_links(expires_at)`,
		// Service settings. The upload policy lives under the key "upload"; the
		// JSON shape is owned by internal/upload.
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

// Options configures the connection pool.
type Options struct {
	// MaxOpenConns caps the pool. Zero or negative means 10.
	MaxOpenConns int
}

// Open opens the PostgreSQL database named by dsn with the default pool
// settings.
func Open(dsn string) (*DB, error) {
	return OpenWithOptions(dsn, Options{})
}

// OpenWithOptions opens the PostgreSQL database named by dsn. The pool is
// capped at opt.MaxOpenConns open connections (10 by default) and keeps the
// same number idle.
func OpenWithOptions(dsn string, opt Options) (*DB, error) {
	if dsn == "" {
		return nil, errors.New("store: empty database URL")
	}
	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open database: %w", err)
	}
	maxConns := opt.MaxOpenConns
	if maxConns <= 0 {
		maxConns = 10
	}
	sqlDB.SetMaxOpenConns(maxConns)
	sqlDB.SetMaxIdleConns(maxConns)

	if err := sqlDB.Ping(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("store: open database: %w", err)
	}
	return &DB{DB: sqlDB}, nil
}

// Exec runs a statement with arguments bound to ctx. It exists so callers hold
// a *store.DB and never reach for the context-free embedded Exec; the render
// worker and backup paths need it.
func (db *DB) Exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return db.DB.ExecContext(ctx, query, args...)
}

// ServerMajorVersion returns the PostgreSQL server's major version (17 for
// 17.x). Backup uses it to refuse a dump tool older than the server.
func (db *DB) ServerMajorVersion(ctx context.Context) (int, error) {
	var major int
	if err := db.QueryRowContext(ctx,
		"SELECT current_setting('server_version_num')::int / 10000").Scan(&major); err != nil {
		return 0, fmt.Errorf("store: read server version: %w", err)
	}
	return major, nil
}

// Migrate brings the database to SchemaVersion. It is safe to call on every
// start and from concurrent processes: the whole step runs in one transaction
// under an advisory lock, and the version lives in schema_migrations.
func (db *DB) Migrate() error {
	if db == nil || db.DB == nil {
		return errors.New("store: migrate on nil database")
	}
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin migration: %w", err)
	}
	defer tx.Rollback() // no-op after a successful Commit

	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(736692620300)"); err != nil {
		return fmt.Errorf("store: acquire migration lock: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"CREATE TABLE IF NOT EXISTS schema_migrations ("+
			"version INTEGER PRIMARY KEY, "+
			"applied_at TIMESTAMPTZ NOT NULL DEFAULT now())"); err != nil {
		return fmt.Errorf("store: create schema_migrations: %w", err)
	}

	var version int
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&version); err != nil {
		return fmt.Errorf("store: read schema version: %w", err)
	}
	switch {
	case version < 0:
		return fmt.Errorf("store: database schema version %d is invalid", version)
	case version > SchemaVersion:
		return fmt.Errorf("store: database schema v%d is newer than this binary supports (v%d)", version, SchemaVersion)
	}

	for v := version; v < SchemaVersion; v++ {
		for i, stmt := range migrations[v] {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("store: migration v%d statement %d: %w", v+1, i+1, err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO schema_migrations(version) VALUES ($1)", v+1); err != nil {
			return fmt.Errorf("store: record schema version %d: %w", v+1, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit migration v%d: %w", SchemaVersion, err)
	}
	return nil
}

// isUniqueViolation reports a PostgreSQL unique_violation (SQLSTATE 23505).
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return false
}

// timeValue converts an instant to the time.Time bound to a TIMESTAMPTZ
// parameter, always in UTC.
func timeValue(t time.Time) time.Time {
	return t.UTC()
}

// nullableTime converts a nil or zero instant to SQL NULL.
func nullableTime(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return t.UTC()
}
