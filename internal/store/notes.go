package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrStaleIndex reports that UpsertNote refused to move a row backwards: the
// index already holds a higher revision than the document handed to it. The
// file is still the truth, so callers log this and let reindex repair the row.
var ErrStaleIndex = errors.New("store: stale note index")

// Note is the derived index row for one note.md. BodyText is the body as
// stored and is only loaded by NoteByID; list queries leave it empty so a long
// note does not cost 2 MiB per row.
type Note struct {
	ID         string
	UserID     string
	Title      string
	CreatedAt  time.Time
	UpdatedAt  time.Time
	Revision   int
	BodyText   string
	DeletedAt  *time.Time
	SizeBytes  int64
	HasMermaid bool
}

// noteColumns lists every column NoteByID scans, in scan order.
const noteColumns = "id, user_id, title, created_at, updated_at, revision, body_text, deleted_at, size_bytes, has_mermaid"

// noteSummaryColumns is noteColumns without the body, for list queries.
const noteSummaryColumns = "id, user_id, title, created_at, updated_at, revision, deleted_at, size_bytes, has_mermaid"

// UpsertNote writes n into the derived index. It is safe to call for both a
// create and an update: the conflict clause rewrites the content columns and
// never touches the render columns (rendered_revision, render_status,
// render_error, render_started_at), which the render worker owns.
//
// The update is guarded by "excluded.revision >= notes.revision" so a slow
// write can never roll the index back to an older revision; that refusal
// returns ErrStaleIndex. Reindex (which reads the files) is the repair path.
func (db *DB) UpsertNote(ctx context.Context, n Note) error {
	if n.ID == "" {
		return errors.New("store: upsert note: empty id")
	}
	if n.UserID == "" {
		return errors.New("store: upsert note: empty user id")
	}
	if n.Revision < 1 {
		return fmt.Errorf("store: upsert note %q: revision %d must be at least 1", n.ID, n.Revision)
	}

	res, err := db.Exec(ctx,
		"INSERT INTO notes (id, user_id, title, created_at, updated_at, revision, body_text, deleted_at, size_bytes, has_mermaid) "+
			"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) "+
			"ON CONFLICT(id) DO UPDATE SET "+
			"user_id = excluded.user_id, "+
			"title = excluded.title, "+
			"created_at = excluded.created_at, "+
			"updated_at = excluded.updated_at, "+
			"revision = excluded.revision, "+
			"body_text = excluded.body_text, "+
			"deleted_at = excluded.deleted_at, "+
			"size_bytes = excluded.size_bytes, "+
			"has_mermaid = excluded.has_mermaid "+
			"WHERE excluded.revision >= notes.revision",
		n.ID, n.UserID, n.Title, formatTime(n.CreatedAt), formatTime(n.UpdatedAt), n.Revision,
		n.BodyText, nullableTime(n.DeletedAt), n.SizeBytes, boolToInt(n.HasMermaid))
	if err != nil {
		return fmt.Errorf("store: upsert note %q: %w", n.ID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: upsert note %q: %w", n.ID, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: note %q revision %d", ErrStaleIndex, n.ID, n.Revision)
	}
	return nil
}

// NoteByID returns the note row with the given id, including a soft-deleted
// one: the HTTP layer decides whether the caller may see it. A missing row
// returns an error satisfying errors.Is(err, ErrNotFound) and
// errors.Is(err, sql.ErrNoRows).
func (db *DB) NoteByID(ctx context.Context, id string) (Note, error) {
	row := db.QueryRowContext(ctx, "SELECT "+noteColumns+" FROM notes WHERE id = ?", id)
	n, err := scanNote(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Note{}, fmt.Errorf("%w: note %q: %w", ErrNotFound, id, err)
	}
	if err != nil {
		return Note{}, fmt.Errorf("store: note %q: %w", id, err)
	}
	return n, nil
}

// ListNotes returns the live notes owned by userID, newest first. Ordering is
// "updated_at DESC, id DESC": timestamps are second precision, so the id is
// what makes the order deterministic for notes saved in the same second.
//
// A non-empty q filters with a trimmed-down full-text search: a case
// insensitive LIKE over title and body_text. LIKE (not FTS5) is deliberate,
// because FTS5 does not tokenize CJK text; SQLite's LIKE treats % and _ as
// wildcards, so q's own % and _ are escaped and matched literally.
//
// BodyText is left empty in the results.
func (db *DB) ListNotes(ctx context.Context, userID, q string, limit int) ([]Note, error) {
	if limit <= 0 {
		limit = 50
	}

	query := "SELECT " + noteSummaryColumns + " FROM notes WHERE user_id = ? AND deleted_at IS NULL"
	args := []any{userID}
	if q != "" {
		pattern := "%" + escapeLike(q) + "%"
		query += " AND (title LIKE ? ESCAPE '\\' OR body_text LIKE ? ESCAPE '\\')"
		args = append(args, pattern, pattern)
	}
	query += " ORDER BY updated_at DESC, id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list notes for %q: %w", userID, err)
	}
	defer rows.Close()

	notes := make([]Note, 0, limit)
	for rows.Next() {
		n, err := scanNoteSummary(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list notes for %q: %w", userID, err)
		}
		notes = append(notes, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list notes for %q: %w", userID, err)
	}
	return notes, nil
}

// ListDeletedNotes returns every soft-deleted note owned by userID, newest
// first. Task 10 moves these directories to data/trash and only needs this
// accessor; it must not have to reach into the HTTP layer.
func (db *DB) ListDeletedNotes(ctx context.Context, userID string) ([]Note, error) {
	rows, err := db.QueryContext(ctx,
		"SELECT "+noteSummaryColumns+" FROM notes WHERE user_id = ? AND deleted_at IS NOT NULL "+
			"ORDER BY updated_at DESC, id DESC", userID)
	if err != nil {
		return nil, fmt.Errorf("store: list deleted notes for %q: %w", userID, err)
	}
	defer rows.Close()

	notes := make([]Note, 0)
	for rows.Next() {
		n, err := scanNoteSummary(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list deleted notes for %q: %w", userID, err)
		}
		notes = append(notes, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list deleted notes for %q: %w", userID, err)
	}
	return notes, nil
}

// scanNote scans a row that includes body_text.
func scanNote(row rowScanner) (Note, error) {
	var (
		n         Note
		created   string
		updated   string
		isMermaid int
		deleted   sql.NullString
	)
	if err := row.Scan(&n.ID, &n.UserID, &n.Title, &created, &updated, &n.Revision,
		&n.BodyText, &deleted, &n.SizeBytes, &isMermaid); err != nil {
		return Note{}, err
	}
	return finishNoteScan(n, created, updated, deleted, isMermaid)
}

// scanNoteSummary scans a row without body_text.
func scanNoteSummary(row rowScanner) (Note, error) {
	var (
		n         Note
		created   string
		updated   string
		isMermaid int
		deleted   sql.NullString
	)
	if err := row.Scan(&n.ID, &n.UserID, &n.Title, &created, &updated, &n.Revision,
		&deleted, &n.SizeBytes, &isMermaid); err != nil {
		return Note{}, err
	}
	return finishNoteScan(n, created, updated, deleted, isMermaid)
}

func finishNoteScan(n Note, created, updated string, deleted sql.NullString, isMermaid int) (Note, error) {
	var err error
	if n.CreatedAt, err = parseTime(created); err != nil {
		return Note{}, fmt.Errorf("bad created_at %q: %w", created, err)
	}
	if n.UpdatedAt, err = parseTime(updated); err != nil {
		return Note{}, fmt.Errorf("bad updated_at %q: %w", updated, err)
	}
	n.HasMermaid = isMermaid != 0
	if deleted.Valid {
		t, err := parseTime(deleted.String)
		if err != nil {
			return Note{}, fmt.Errorf("bad deleted_at %q: %w", deleted.String, err)
		}
		n.DeletedAt = &t
	}
	return n, nil
}

// nullableTime renders a nil or zero instant as SQL NULL.
func nullableTime(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return formatTime(*t)
}

// escapeLike makes s a literal LIKE pattern fragment: the wildcards % and _,
// and the escape character itself, are backslash-escaped. Queries must use
// ESCAPE '\\' for the backslash to take effect.
func escapeLike(s string) string {
	return strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(s)
}
