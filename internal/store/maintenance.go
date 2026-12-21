package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"
)

// IndexRow is one note row together with the render bookkeeping that reindex
// and the render CLI inspect. Reindex compares the file-derived fields against
// these values to report an accurate Inserted/Updated split without rewriting
// rows that already match.
type IndexRow struct {
	Note
	RenderedRevision *int
	RenderStatus     string
}

// AllNotes returns every note row, including trashed ones, ordered by id.
// The result is small enough to hold in memory: it carries body_text, but the
// index is derived and a full rebuild is the recovery path.
func (db *DB) AllNotes(ctx context.Context) ([]IndexRow, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, user_id, title, created_at, updated_at, revision, body_text,
		       deleted_at, size_bytes, has_mermaid, rendered_revision, render_status
		FROM notes ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list notes: %w", err)
	}
	defer rows.Close()

	var out []IndexRow
	for rows.Next() {
		var (
			r        IndexRow
			created  string
			updated  string
			deleted  sql.NullString
			mermaid  int
			rendered sql.NullInt64
		)
		if err := rows.Scan(&r.ID, &r.UserID, &r.Title, &created, &updated, &r.Revision,
			&r.BodyText, &deleted, &r.SizeBytes, &mermaid, &rendered, &r.RenderStatus); err != nil {
			return nil, fmt.Errorf("scan note row: %w", err)
		}
		n, err := finishNoteScan(r.Note, created, updated, deleted, mermaid)
		if err != nil {
			return nil, err
		}
		r.Note = n
		if rendered.Valid {
			v := int(rendered.Int64)
			r.RenderedRevision = &v
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Close before the second query: the pool has one connection.
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("list notes: %w", err)
	}
	if len(out) > 0 {
		ids := make([]string, len(out))
		pos := make(map[string]int, len(out))
		for i := range out {
			ids[i] = out[i].ID
			pos[out[i].ID] = i
		}
		byNote, err := loadNoteTagIDs(ctx, db, ids)
		if err != nil {
			return nil, err
		}
		for id, tags := range byNote {
			if i, ok := pos[id]; ok {
				out[i].TagIDs = tags
			}
		}
	}
	return out, nil
}

// UpsertNoteFromFile writes a row rebuilt from note.md. Unlike UpsertNote it
// has no revision guard: reindex treats the file as truth even when the index
// is ahead of it (a restored directory, a hand-edited revision), and the whole
// point of the pass is to converge the index on the file.
func (db *DB) UpsertNoteFromFile(ctx context.Context, n Note) error {
	if n.ID == "" || n.UserID == "" {
		return errors.New("store: note id and user id are required")
	}
	if n.Revision < 1 {
		return errors.New("store: note revision must be positive")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("upsert note %s from file: %w", n.ID, err)
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(ctx, `
		INSERT INTO notes (id, user_id, title, created_at, updated_at, revision,
		                   body_text, deleted_at, size_bytes, has_mermaid)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			user_id = excluded.user_id,
			title = excluded.title,
			created_at = excluded.created_at,
			updated_at = excluded.updated_at,
			revision = excluded.revision,
			body_text = excluded.body_text,
			deleted_at = excluded.deleted_at,
			size_bytes = excluded.size_bytes,
			has_mermaid = excluded.has_mermaid,
			-- A body (or mermaid) change at the same revision still invalidates
			-- the artifact: the worker only compares revisions, so leaving the
			-- row "ready" here would serve the old index.html forever. Drop the
			-- render bookkeeping whenever the rendered input changed so the
			-- queue converges the artifact.
			render_status = CASE
				WHEN notes.body_text = excluded.body_text AND notes.has_mermaid = excluded.has_mermaid
				THEN notes.render_status ELSE 'queued' END,
			rendered_revision = CASE
				WHEN notes.body_text = excluded.body_text AND notes.has_mermaid = excluded.has_mermaid
				THEN notes.rendered_revision ELSE NULL END,
			render_error = CASE
				WHEN notes.body_text = excluded.body_text AND notes.has_mermaid = excluded.has_mermaid
				THEN notes.render_error ELSE NULL END,
			render_started_at = CASE
				WHEN notes.body_text = excluded.body_text AND notes.has_mermaid = excluded.has_mermaid
				THEN notes.render_started_at ELSE NULL END`,
		n.ID, n.UserID, n.Title, formatTime(n.CreatedAt), formatTime(n.UpdatedAt),
		n.Revision, n.BodyText, nullableTime(n.DeletedAt), n.SizeBytes, boolInt(n.HasMermaid))
	if err != nil {
		return fmt.Errorf("upsert note %s from file: %w", n.ID, err)
	}
	if err := replaceNoteTags(ctx, tx, n.ID, n.UserID, n.TagIDs); err != nil {
		return fmt.Errorf("upsert note %s from file tags: %w", n.ID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("upsert note %s from file: %w", n.ID, err)
	}
	return nil
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// DeleteNoteRow removes one derived row. Reindex calls it once the directory is
// gone; missing rows are not an error so a retried pass stays idempotent.
func (db *DB) DeleteNoteRow(ctx context.Context, id string) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("delete note row %s: %w", id, err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `DELETE FROM notes WHERE id = ?`, id)
	if err != nil {
		return false, fmt.Errorf("delete note row %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	// The foreign key cascades when notes is deleted; delete explicitly too so
	// the derived relations are cleared regardless of the pragma state.
	if _, err := tx.ExecContext(ctx, `DELETE FROM note_tags WHERE note_id = ?`, id); err != nil {
		return false, fmt.Errorf("delete note row %s relations: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("delete note row %s: %w", id, err)
	}
	return n > 0, nil
}

// DeleteNoteRowIfDeleted removes one trashed row, but only while its
// deleted_at still matches the instant the caller observed. Purge uses it as a
// compare-and-swap: a note restored between the scan and the delete keeps its
// row (and therefore its directory), so a purge decided on an older view can
// never remove the live row of a note that has since come back.
//
// The boolean reports whether the row was removed; false means the CAS lost,
// which callers treat as "skip, someone else owns this note now".
func (db *DB) DeleteNoteRowIfDeleted(ctx context.Context, id string, deletedAt time.Time) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("delete note row %s: %w", id, err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `DELETE FROM notes WHERE id = ? AND deleted_at = ?`, id, formatTime(deletedAt))
	if err != nil {
		return false, fmt.Errorf("delete note row %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	// Only clear relations when the CAS actually removed the row. A restored
	// note must keep its tags.
	if n > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM note_tags WHERE note_id = ?`, id); err != nil {
			return false, fmt.Errorf("delete note row %s relations: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("delete note row %s: %w", id, err)
	}
	return n > 0, nil
}

// QueueStaleRenders marks every live note whose artifact is missing, older than
// its revision, or whose last render failed as queued. This is the convergence
// step after a restore and the repair behind `notebook render -stale`: a failed
// render is otherwise only retried through the per-note API, which the CLI
// cannot reach while the service holds the data directory.
func (db *DB) QueueStaleRenders(ctx context.Context) (int64, error) {
	res, err := db.ExecContext(ctx, `
		UPDATE notes
		SET render_status = 'queued', render_started_at = NULL, render_error = NULL
		WHERE deleted_at IS NULL
		  AND (rendered_revision IS NULL OR rendered_revision != revision
		       OR render_status = 'failed')`)
	if err != nil {
		return 0, fmt.Errorf("queue stale renders: %w", err)
	}
	return res.RowsAffected()
}

// QueueAllRenders marks every live note queued, for notebook render --all.
func (db *DB) QueueAllRenders(ctx context.Context) (int64, error) {
	res, err := db.ExecContext(ctx, `
		UPDATE notes
		SET render_status = 'queued', render_started_at = NULL, render_error = NULL
		WHERE deleted_at IS NULL`)
	if err != nil {
		return 0, fmt.Errorf("queue all renders: %w", err)
	}
	return res.RowsAffected()
}

// CountNoteRows returns live and trashed row counts. The backup manifest
// records them so an operator can compare a snapshot with the live index. It is
// named apart from CountNotes, which counts one user's filtered live notes.
func (db *DB) CountNoteRows(ctx context.Context) (live, trashed int, err error) {
	rows, err := db.QueryContext(ctx, `SELECT deleted_at IS NOT NULL, COUNT(*) FROM notes GROUP BY 1`)
	if err != nil {
		return 0, 0, fmt.Errorf("count notes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var trashedFlag int
		var n int
		if err := rows.Scan(&trashedFlag, &n); err != nil {
			return 0, 0, err
		}
		if trashedFlag != 0 {
			trashed = n
		} else {
			live = n
		}
	}
	return live, trashed, rows.Err()
}

// VacuumInto writes a consistent copy of the database with SQLite's own
// VACUUM INTO. A file copy of a live WAL database would miss committed frames
// still sitting in the -wal file; this cannot.
func (db *DB) VacuumInto(ctx context.Context, path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("vacuum into %s: destination exists", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		return fmt.Errorf("vacuum into %s: %w", path, err)
	}
	return nil
}

// Close is idempotent enough for CLI paths that hand the DB to a restore.
func (db *DB) Close() error {
	if db == nil || db.DB == nil {
		return nil
	}
	return db.DB.Close()
}
