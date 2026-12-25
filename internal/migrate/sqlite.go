package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const legacySQLiteVersion = 7

type oldUser struct {
	ID          string
	Username    string
	PassHash    string
	Role        string
	Disabled    bool
	CreatedAt   time.Time
	LastLoginAt *time.Time
}

type oldSession struct {
	ID        string
	UserID    string
	CreatedAt time.Time
	ExpiresAt time.Time
	UA        string
}

type oldAuditEntry struct {
	ID       string
	ActorID  string
	Action   string
	TargetID string
	At       time.Time
}

type oldNote struct {
	ID               string
	UserID           string
	Title            string
	CreatedAt        time.Time
	UpdatedAt        time.Time
	Revision         int
	BodyText         string
	RenderedRevision *int
	RenderStatus     string
	RenderError      *string
	RenderStartedAt  *time.Time
	DeletedAt        *time.Time
	SizeBytes        int64
	HasMermaid       bool
}

type oldAPIToken struct {
	ID         string
	UserID     string
	Name       string
	TokenHash  string
	Prefix     string
	CreatedAt  time.Time
	LastUsedAt *time.Time
	RevokedAt  *time.Time
}

type oldShareLink struct {
	ID        string
	UserID    string
	NoteID    string
	TokenHash string
	CreatedAt time.Time
	ExpiresAt time.Time
	RevokedAt *time.Time
}

type oldTag struct {
	ID      string
	UserID  string
	Name    string
	NameKey string
}

type oldNoteTag struct {
	UserID string
	NoteID string
	TagID  string
}

type oldTagShareLink struct {
	ID        string
	UserID    string
	TagID     string
	TokenHash string
	CreatedAt time.Time
	ExpiresAt *time.Time
	RevokedAt *time.Time
}

type oldSetting struct {
	Key   string
	Value string
}

type oldData struct {
	Users         []oldUser
	Sessions      []oldSession
	AuditLog      []oldAuditEntry
	Notes         []oldNote
	APITokens     []oldAPIToken
	ShareLinks    []oldShareLink
	Tags          []oldTag
	NoteTags      []oldNoteTag
	TagShareLinks []oldTagShareLink
	Settings      []oldSetting
}

// readOldDatabase opens the old SQLite database strictly read-only and loads
// every row from all ten legacy tables. The returned data is detached from the
// database; the connection is closed before returning.
func readOldDatabase(ctx context.Context, dataDir string) (oldData, error) {
	path := filepath.Join(dataDir, "notebook.db")
	if _, err := os.Stat(path); err != nil {
		return oldData{}, fmt.Errorf("migrate: open old database %s: %w", path, err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return oldData{}, fmt.Errorf("migrate: resolve old database %s: %w", path, err)
	}
	u := url.URL{Scheme: "file", Path: abs}
	q := u.Query()
	q.Set("mode", "ro")
	q.Set("_pragma", "query_only(1)")
	u.RawQuery = q.Encode()

	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return oldData{}, fmt.Errorf("migrate: open old database %s: %w", path, err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	var data oldData
	if err := readOldSchema(ctx, db, &data); err != nil {
		return oldData{}, err
	}
	return data, nil
}

func readOldSchema(ctx context.Context, db *sql.DB, data *oldData) error {
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("migrate: read old database user_version: %w", err)
	}
	if version != legacySQLiteVersion {
		return fmt.Errorf("migrate: old SQLite database is schema version %d, want %d; start the old binary once so it upgrades the database, then retry", version, legacySQLiteVersion)
	}

	if err := readUsers(ctx, db, data); err != nil {
		return err
	}
	if err := readSessions(ctx, db, data); err != nil {
		return err
	}
	if err := readAuditLog(ctx, db, data); err != nil {
		return err
	}
	if err := readNotes(ctx, db, data); err != nil {
		return err
	}
	if err := readAPITokens(ctx, db, data); err != nil {
		return err
	}
	if err := readShareLinks(ctx, db, data); err != nil {
		return err
	}
	if err := readTags(ctx, db, data); err != nil {
		return err
	}
	if err := readNoteTags(ctx, db, data); err != nil {
		return err
	}
	if err := readTagShareLinks(ctx, db, data); err != nil {
		return err
	}
	if err := readSettings(ctx, db, data); err != nil {
		return err
	}
	return nil
}

func readUsers(ctx context.Context, db *sql.DB, data *oldData) error {
	rows, err := db.QueryContext(ctx, `SELECT id, username, pass_hash, role, disabled, created_at, last_login_at FROM users ORDER BY id`)
	if err != nil {
		return fmt.Errorf("migrate: read users: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			r         oldUser
			disabled  int
			createdAt string
			lastLogin sql.NullString
		)
		if err := rows.Scan(&r.ID, &r.Username, &r.PassHash, &r.Role, &disabled, &createdAt, &lastLogin); err != nil {
			return fmt.Errorf("migrate: scan users: %w", err)
		}
		t, err := parseOldTime("users", "created_at", createdAt)
		if err != nil {
			return err
		}
		r.CreatedAt = t
		r.LastLoginAt, err = parseNullableOldTime("users", "last_login_at", lastLogin)
		if err != nil {
			return err
		}
		r.Disabled, err = parseOldBool("users", "disabled", disabled)
		if err != nil {
			return err
		}
		data.Users = append(data.Users, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("migrate: read users: %w", err)
	}
	return nil
}

func readSessions(ctx context.Context, db *sql.DB, data *oldData) error {
	rows, err := db.QueryContext(ctx, `SELECT id, user_id, created_at, expires_at, ua FROM sessions ORDER BY id`)
	if err != nil {
		return fmt.Errorf("migrate: read sessions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			r                    oldSession
			createdAt, expiresAt string
		)
		if err := rows.Scan(&r.ID, &r.UserID, &createdAt, &expiresAt, &r.UA); err != nil {
			return fmt.Errorf("migrate: scan sessions: %w", err)
		}
		if r.CreatedAt, err = parseOldTime("sessions", "created_at", createdAt); err != nil {
			return err
		}
		if r.ExpiresAt, err = parseOldTime("sessions", "expires_at", expiresAt); err != nil {
			return err
		}
		data.Sessions = append(data.Sessions, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("migrate: read sessions: %w", err)
	}
	return nil
}

func readAuditLog(ctx context.Context, db *sql.DB, data *oldData) error {
	rows, err := db.QueryContext(ctx, `SELECT id, actor_id, action, target_id, at FROM audit_log ORDER BY id`)
	if err != nil {
		return fmt.Errorf("migrate: read audit_log: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			r  oldAuditEntry
			at string
		)
		if err := rows.Scan(&r.ID, &r.ActorID, &r.Action, &r.TargetID, &at); err != nil {
			return fmt.Errorf("migrate: scan audit_log: %w", err)
		}
		t, err := parseOldTime("audit_log", "at", at)
		if err != nil {
			return err
		}
		r.At = t
		data.AuditLog = append(data.AuditLog, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("migrate: read audit_log: %w", err)
	}
	return nil
}

func readNotes(ctx context.Context, db *sql.DB, data *oldData) error {
	rows, err := db.QueryContext(ctx, `SELECT id, user_id, title, created_at, updated_at, revision, body_text, rendered_revision, render_status, render_error, render_started_at, deleted_at, size_bytes, has_mermaid FROM notes ORDER BY id`)
	if err != nil {
		return fmt.Errorf("migrate: read notes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			r                                         oldNote
			createdAt, updatedAt                      string
			renderedRevision                          sql.NullInt64
			renderError, renderStartedAt, deletedAtNS sql.NullString
			hasMermaid                                int
		)
		if err := rows.Scan(&r.ID, &r.UserID, &r.Title, &createdAt, &updatedAt, &r.Revision, &r.BodyText, &renderedRevision, &r.RenderStatus, &renderError, &renderStartedAt, &deletedAtNS, &r.SizeBytes, &hasMermaid); err != nil {
			return fmt.Errorf("migrate: scan notes: %w", err)
		}
		var err error
		if r.CreatedAt, err = parseOldTime("notes", "created_at", createdAt); err != nil {
			return err
		}
		if r.UpdatedAt, err = parseOldTime("notes", "updated_at", updatedAt); err != nil {
			return err
		}
		if renderedRevision.Valid {
			v := int(renderedRevision.Int64)
			r.RenderedRevision = &v
		}
		if renderError.Valid {
			v := renderError.String
			r.RenderError = &v
		}
		if r.RenderStartedAt, err = parseNullableOldTime("notes", "render_started_at", renderStartedAt); err != nil {
			return err
		}
		if r.DeletedAt, err = parseNullableOldTime("notes", "deleted_at", deletedAtNS); err != nil {
			return err
		}
		if r.HasMermaid, err = parseOldBool("notes", "has_mermaid", hasMermaid); err != nil {
			return err
		}
		data.Notes = append(data.Notes, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("migrate: read notes: %w", err)
	}
	return nil
}

func readAPITokens(ctx context.Context, db *sql.DB, data *oldData) error {
	rows, err := db.QueryContext(ctx, `SELECT id, user_id, name, token_hash, prefix, created_at, last_used_at, revoked_at FROM api_tokens ORDER BY id`)
	if err != nil {
		return fmt.Errorf("migrate: read api_tokens: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			r                       oldAPIToken
			createdAt               string
			lastUsedAt, revokedAtNS sql.NullString
		)
		if err := rows.Scan(&r.ID, &r.UserID, &r.Name, &r.TokenHash, &r.Prefix, &createdAt, &lastUsedAt, &revokedAtNS); err != nil {
			return fmt.Errorf("migrate: scan api_tokens: %w", err)
		}
		var err error
		if r.CreatedAt, err = parseOldTime("api_tokens", "created_at", createdAt); err != nil {
			return err
		}
		if r.LastUsedAt, err = parseNullableOldTime("api_tokens", "last_used_at", lastUsedAt); err != nil {
			return err
		}
		if r.RevokedAt, err = parseNullableOldTime("api_tokens", "revoked_at", revokedAtNS); err != nil {
			return err
		}
		data.APITokens = append(data.APITokens, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("migrate: read api_tokens: %w", err)
	}
	return nil
}

func readShareLinks(ctx context.Context, db *sql.DB, data *oldData) error {
	rows, err := db.QueryContext(ctx, `SELECT id, user_id, note_id, token_hash, created_at, expires_at, revoked_at FROM share_links ORDER BY id`)
	if err != nil {
		return fmt.Errorf("migrate: read share_links: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			r                    oldShareLink
			createdAt, expiresAt string
			revokedAtNS          sql.NullString
		)
		if err := rows.Scan(&r.ID, &r.UserID, &r.NoteID, &r.TokenHash, &createdAt, &expiresAt, &revokedAtNS); err != nil {
			return fmt.Errorf("migrate: scan share_links: %w", err)
		}
		var err error
		if r.CreatedAt, err = parseOldTime("share_links", "created_at", createdAt); err != nil {
			return err
		}
		if r.ExpiresAt, err = parseOldTime("share_links", "expires_at", expiresAt); err != nil {
			return err
		}
		if r.RevokedAt, err = parseNullableOldTime("share_links", "revoked_at", revokedAtNS); err != nil {
			return err
		}
		data.ShareLinks = append(data.ShareLinks, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("migrate: read share_links: %w", err)
	}
	return nil
}

func readTags(ctx context.Context, db *sql.DB, data *oldData) error {
	rows, err := db.QueryContext(ctx, `SELECT id, user_id, name, name_key FROM tags ORDER BY id`)
	if err != nil {
		return fmt.Errorf("migrate: read tags: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r oldTag
		if err := rows.Scan(&r.ID, &r.UserID, &r.Name, &r.NameKey); err != nil {
			return fmt.Errorf("migrate: scan tags: %w", err)
		}
		data.Tags = append(data.Tags, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("migrate: read tags: %w", err)
	}
	return nil
}

func readNoteTags(ctx context.Context, db *sql.DB, data *oldData) error {
	rows, err := db.QueryContext(ctx, `SELECT user_id, note_id, tag_id FROM note_tags ORDER BY user_id, note_id, tag_id`)
	if err != nil {
		return fmt.Errorf("migrate: read note_tags: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r oldNoteTag
		if err := rows.Scan(&r.UserID, &r.NoteID, &r.TagID); err != nil {
			return fmt.Errorf("migrate: scan note_tags: %w", err)
		}
		data.NoteTags = append(data.NoteTags, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("migrate: read note_tags: %w", err)
	}
	return nil
}

func readTagShareLinks(ctx context.Context, db *sql.DB, data *oldData) error {
	rows, err := db.QueryContext(ctx, `SELECT id, user_id, tag_id, token_hash, created_at, expires_at, revoked_at FROM tag_share_links ORDER BY id`)
	if err != nil {
		return fmt.Errorf("migrate: read tag_share_links: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			r                      oldTagShareLink
			createdAt              string
			expiresAt, revokedAtNS sql.NullString
		)
		if err := rows.Scan(&r.ID, &r.UserID, &r.TagID, &r.TokenHash, &createdAt, &expiresAt, &revokedAtNS); err != nil {
			return fmt.Errorf("migrate: scan tag_share_links: %w", err)
		}
		var err error
		if r.CreatedAt, err = parseOldTime("tag_share_links", "created_at", createdAt); err != nil {
			return err
		}
		if r.ExpiresAt, err = parseNullableOldTime("tag_share_links", "expires_at", expiresAt); err != nil {
			return err
		}
		if r.RevokedAt, err = parseNullableOldTime("tag_share_links", "revoked_at", revokedAtNS); err != nil {
			return err
		}
		data.TagShareLinks = append(data.TagShareLinks, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("migrate: read tag_share_links: %w", err)
	}
	return nil
}

func readSettings(ctx context.Context, db *sql.DB, data *oldData) error {
	rows, err := db.QueryContext(ctx, `SELECT key, value FROM settings ORDER BY key`)
	if err != nil {
		return fmt.Errorf("migrate: read settings: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r oldSetting
		if err := rows.Scan(&r.Key, &r.Value); err != nil {
			return fmt.Errorf("migrate: scan settings: %w", err)
		}
		data.Settings = append(data.Settings, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("migrate: read settings: %w", err)
	}
	return nil
}

func parseOldTime(table, column, value string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("migrate: %s.%s: invalid RFC3339 timestamp %q: %w", table, column, value, err)
	}
	return t.UTC(), nil
}

func parseNullableOldTime(table, column string, value sql.NullString) (*time.Time, error) {
	if !value.Valid {
		return nil, nil
	}
	t, err := parseOldTime(table, column, value.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func parseOldBool(table, column string, value int) (bool, error) {
	switch value {
	case 0:
		return false, nil
	case 1:
		return true, nil
	default:
		return false, fmt.Errorf("migrate: %s.%s: invalid boolean value %d, want 0 or 1", table, column, value)
	}
}
