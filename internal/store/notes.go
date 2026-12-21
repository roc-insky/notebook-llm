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
	// TagIDs are the derived note-tag relations, sorted by tag ID. They are
	// read from note_tags and written by UpsertNote/UpsertNoteFromFile.
	TagIDs []string
}

// noteColumns lists every column NoteByID scans, in scan order.
const noteColumns = "id, user_id, title, created_at, updated_at, revision, body_text, deleted_at, size_bytes, has_mermaid"

// noteSummaryColumns is noteColumns without the body, for list queries.
const noteSummaryColumns = "id, user_id, title, created_at, updated_at, revision, deleted_at, size_bytes, has_mermaid"

// UpsertNote writes n into the derived index. It is safe to call for both a
// create and an update: the conflict clause rewrites the content columns and
// leaves rendered_revision alone. It does move the render bookkeeping when the
// revision advances: content that changed invalidates both a ready artifact and
// a recorded failure, so the row goes back to queued and the error clears. The
// worker still owns the transitions after that (rendering -> ready/failed).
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

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: upsert note %q: %w", n.ID, err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx,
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
			"has_mermaid = excluded.has_mermaid, "+
			// A newer revision means the note's content changed, so any earlier
			// render result (ready or failed) describes text that no longer
			// exists. Queue the new revision here instead of waiting for the
			// worker: without this, a failed render would stick forever, and a
			// note saved after the renderer is fixed would keep serving the old
			// artifact with the old error.
			"render_status = CASE WHEN excluded.revision > notes.revision THEN 'queued' ELSE notes.render_status END, "+
			"render_error = CASE WHEN excluded.revision > notes.revision THEN NULL ELSE notes.render_error END, "+
			"render_started_at = CASE WHEN excluded.revision > notes.revision THEN NULL ELSE notes.render_started_at END "+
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
	// The note row and its derived tag relations are one transaction: a stale
	// upsert must not clear relations, and a failed relation write must not
	// leave a half-saved note.
	if err := replaceNoteTags(ctx, tx, n.ID, n.UserID, n.TagIDs); err != nil {
		return fmt.Errorf("store: upsert note %q tags: %w", n.ID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: upsert note %q: %w", n.ID, err)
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
	byNote, err := loadNoteTagIDs(ctx, db, []string{n.ID})
	if err != nil {
		return Note{}, fmt.Errorf("store: note %q tags: %w", id, err)
	}
	n.TagIDs = byNote[n.ID]
	return n, nil
}

// notesWhere builds the WHERE clause shared by the list and count queries: the
// live notes owned by userID, optionally narrowed by the trimmed-down
// full-text search. Keeping it in one place is why a page and its total cannot
// disagree about which rows they describe.
//
// A non-empty q filters with a case insensitive LIKE over title and body_text.
// LIKE (not FTS5) is deliberate, because FTS5 does not tokenize CJK text;
// SQLite's LIKE treats % and _ as wildcards, so q's own % and _ are escaped
// and matched literally.
func notesWhere(userID, q string) (where string, args []any) {
	where = "user_id = ? AND deleted_at IS NULL"
	args = []any{userID}
	if q != "" {
		pattern := "%" + escapeLike(q) + "%"
		where += " AND (title LIKE ? ESCAPE '\\' OR body_text LIKE ? ESCAPE '\\')"
		args = append(args, pattern, pattern)
	}
	return where, args
}

// CountNotes returns how many live notes userID owns. It takes the same q as
// ListNotesPage and builds the same WHERE, so a page and its total always agree.
func (db *DB) CountNotes(ctx context.Context, userID, q string) (int, error) {
	where, args := notesWhere(userID, q)
	var count int
	if err := db.QueryRowContext(ctx,
		"SELECT count(*) FROM notes WHERE "+where, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("store: count notes for %q: %w", userID, err)
	}
	return count, nil
}

// ListNotesPage returns one page of the live notes owned by userID, newest
// first. Ordering is "updated_at DESC, id DESC": timestamps are second
// precision, so the id is what makes the order deterministic for notes saved in
// the same second. A limit of zero or less means 50, the same default
// ListNotes has always used.
//
// BodyText is left empty in the results.
func (db *DB) ListNotesPage(ctx context.Context, userID, q string, limit, offset int) ([]Note, error) {
	if limit <= 0 {
		limit = 50
	}

	where, args := notesWhere(userID, q)
	query := "SELECT " + noteSummaryColumns + " FROM notes WHERE " + where +
		" ORDER BY updated_at DESC, id DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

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
	// Close before the second query: the pool has one connection, so reading
	// tags while these rows are still open would block forever.
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list notes for %q: %w", userID, err)
	}
	if err := populateNoteTags(ctx, db, notes); err != nil {
		return nil, fmt.Errorf("store: list notes for %q tags: %w", userID, err)
	}
	return notes, nil
}

// ListNotes returns the first page of the live notes owned by userID, newest
// first. It keeps its original "newest N" contract for API callers and
// delegates the query so the WHERE clause and ordering cannot drift from the
// paginated list.
func (db *DB) ListNotes(ctx context.Context, userID, q string, limit int) ([]Note, error) {
	return db.ListNotesPage(ctx, userID, q, limit, 0)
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
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list deleted notes for %q: %w", userID, err)
	}
	if err := populateNoteTags(ctx, db, notes); err != nil {
		return nil, fmt.Errorf("store: list deleted notes for %q tags: %w", userID, err)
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

// RenderJob is one unit of render work: the note to render and the revision of
// note.md the worker is rendering. The revision is the worker's freshness
// token: it came from the same row as the claim, and every write-back compares
// it against the row and the file before recording anything.
type RenderJob struct {
	NoteID   string
	UserID   string
	Revision int
}

// renderPendingPredicate is the single definition of "needs rendering". A
// note is pending when no render finished for its current revision:
//
//   - queued is the create default and the manual-requeue state; and
//   - a ready row whose rendered_revision is behind revision had content saved
//     while a render was in flight or after it finished.
//
// failed is deliberately absent: a failed render is only retried through
// EnqueueRender (POST /api/notes/{id}/render). rendering is absent too; the
// worker resets those rows at startup.
const renderPendingPredicate = "(render_status = 'queued' OR " +
	"(render_status = 'ready' AND (rendered_revision IS NULL OR rendered_revision < revision)))"

// ClaimNextRender atomically picks the oldest pending note and marks it
// rendering. The old row is selected with ORDER BY updated_at, id so the
// queue is FIFO and deterministic within one second.
//
// The claim is a transaction: the candidate is read, then updated with the
// same predicate and revision, so a concurrent save either wins the race (the
// UPDATE matches no row and nothing is claimed) or is picked up next time.
// A missing candidate returns an error satisfying errors.Is(err, ErrNotFound).
func (db *DB) ClaimNextRender(ctx context.Context, startedAt time.Time) (RenderJob, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return RenderJob{}, fmt.Errorf("store: claim render: %w", err)
	}
	defer tx.Rollback()

	var job RenderJob
	err = tx.QueryRowContext(ctx,
		"SELECT id, user_id, revision FROM notes WHERE deleted_at IS NULL AND "+renderPendingPredicate+
			" ORDER BY updated_at, id LIMIT 1").Scan(&job.NoteID, &job.UserID, &job.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return RenderJob{}, fmt.Errorf("%w: no queued render: %w", ErrNotFound, err)
	}
	if err != nil {
		return RenderJob{}, fmt.Errorf("store: claim render: %w", err)
	}

	res, err := tx.ExecContext(ctx,
		"UPDATE notes SET render_status = 'rendering', render_started_at = ? "+
			"WHERE id = ? AND revision = ? AND deleted_at IS NULL AND "+renderPendingPredicate,
		formatTime(startedAt), job.NoteID, job.Revision)
	if err != nil {
		return RenderJob{}, fmt.Errorf("store: claim render %q: %w", job.NoteID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return RenderJob{}, fmt.Errorf("store: claim render %q: %w", job.NoteID, err)
	}
	if affected == 0 {
		// The row changed between SELECT and UPDATE: another worker claimed it,
		// or content was saved. Nothing was claimed.
		return RenderJob{}, fmt.Errorf("%w: render note %q changed while claiming", ErrNotFound, job.NoteID)
	}
	if err := tx.Commit(); err != nil {
		return RenderJob{}, fmt.Errorf("store: claim render %q: %w", job.NoteID, err)
	}
	return job, nil
}

// ResetRendering requeues rows stuck in rendering. The worker calls it once at
// startup: a process killed mid-render left render_status='rendering' and
// render_started_at set, and nothing else in the system clears that state.
// It returns how many rows it requeued.
func (db *DB) ResetRendering(ctx context.Context) (int64, error) {
	res, err := db.Exec(ctx,
		"UPDATE notes SET render_status = 'queued', render_started_at = NULL, render_error = NULL "+
			"WHERE render_status = 'rendering'")
	if err != nil {
		return 0, fmt.Errorf("store: reset rendering: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: reset rendering: %w", err)
	}
	return n, nil
}

// EnqueueRender is the manual retry path: it moves a failed note back to
// queued and clears the stale error. It is a no-op for a note that is not
// failed (queued, rendering, or ready), and returns ErrNotFound for an unknown
// or deleted note. It never touches rendered_revision: the artifact on disk
// stays valid until a new render replaces it.
func (db *DB) EnqueueRender(ctx context.Context, noteID string) error {
	res, err := db.Exec(ctx,
		"UPDATE notes SET render_status = 'queued', render_error = NULL, render_started_at = NULL "+
			"WHERE id = ? AND render_status = 'failed' AND deleted_at IS NULL", noteID)
	if err != nil {
		return fmt.Errorf("store: enqueue render %q: %w", noteID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: enqueue render %q: %w", noteID, err)
	}
	if affected > 0 {
		return nil
	}

	var one int
	err = db.QueryRowContext(ctx, "SELECT 1 FROM notes WHERE id = ? AND deleted_at IS NULL", noteID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: note %q: %w", ErrNotFound, noteID, err)
	}
	if err != nil {
		return fmt.Errorf("store: enqueue render %q: %w", noteID, err)
	}
	return nil
}

// MarkRenderReady records a finished artifact for job.Revision. It is a CAS,
// not a blind write: the row must still be rendering at exactly the job's
// revision, and rendered_revision must not already be ahead of it. A newer
// revision saved during the render therefore makes the UPDATE match nothing,
// and the caller must MarkRenderQueued instead of publishing the stale result.
//
// The <= on rendered_revision is intentional: a same-revision manual retry
// (failed after an earlier success at that revision) must be able to become
// ready again. Revision equality is what proves the artifact is fresh.
func (db *DB) MarkRenderReady(ctx context.Context, job RenderJob) (bool, error) {
	res, err := db.Exec(ctx,
		"UPDATE notes SET rendered_revision = ?, render_status = 'ready', "+
			"render_error = NULL, render_started_at = NULL "+
			"WHERE id = ? AND revision = ? AND render_status = 'rendering' "+
			"AND (rendered_revision IS NULL OR rendered_revision <= ?)",
		job.Revision, job.NoteID, job.Revision, job.Revision)
	if err != nil {
		return false, fmt.Errorf("store: mark render ready %q: %w", job.NoteID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: mark render ready %q: %w", job.NoteID, err)
	}
	return affected > 0, nil
}

// MarkRenderQueued returns a claimed row to the queue without recording an
// artifact: the content moved on, or the worker stopped before finishing. It
// only affects a row that is still rendering, so it cannot clobber a newer
// state written by another actor.
func (db *DB) MarkRenderQueued(ctx context.Context, noteID string) error {
	_, err := db.Exec(ctx,
		"UPDATE notes SET render_status = 'queued', render_error = NULL, render_started_at = NULL "+
			"WHERE id = ? AND render_status = 'rendering'", noteID)
	if err != nil {
		return fmt.Errorf("store: mark render queued %q: %w", noteID, err)
	}
	return nil
}

// MarkRenderFailed records a whole-page failure for the claimed render. The
// previous artifact and rendered_revision are left alone: the last good page
// stays on disk and keeps being served.
//
// If note.md moved to a newer revision while the job was failing, the failure
// belongs to content that no longer exists: the row is requeued instead of
// marked failed, and the error is cleared.
func (db *DB) MarkRenderFailed(ctx context.Context, job RenderJob, message string) error {
	_, err := db.Exec(ctx,
		"UPDATE notes SET "+
			"render_status = CASE WHEN revision = ? THEN 'failed' ELSE 'queued' END, "+
			"render_error = CASE WHEN revision = ? THEN ? ELSE NULL END, "+
			"render_started_at = NULL "+
			"WHERE id = ? AND render_status = 'rendering'",
		job.Revision, job.Revision, message, job.NoteID)
	if err != nil {
		return fmt.Errorf("store: mark render failed %q: %w", job.NoteID, err)
	}
	return nil
}
