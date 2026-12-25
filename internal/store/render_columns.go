package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// SyncRevisionFromFile repairs the derived index after the render worker found
// note.md at a different revision than the row it claimed. The file is the
// source of truth (the index is only a cache that indexNote maintains
// best-effort), so revision, updated_at and title are copied from the front
// matter.
//
// The write is still a compare-and-swap: it applies only while the row is still
// rendering at oldRevision, the revision the worker claimed. A concurrent save,
// trash or restore that moved the row is therefore never clobbered; the caller
// learns from synced=false and requeues. Render columns other than
// render_status are left alone: rendered_revision still describes the last good
// artifact on disk, and the caller returns the row to the queue itself.
func (db *DB) SyncRevisionFromFile(ctx context.Context, id string, oldRevision, revision int, updatedAt time.Time, title string) (bool, error) {
	if id == "" {
		return false, fmt.Errorf("store: sync revision: empty id")
	}
	if revision < 1 {
		return false, fmt.Errorf("store: sync revision %q: revision %d must be at least 1", id, revision)
	}
	if updatedAt.IsZero() {
		return false, fmt.Errorf("store: sync revision %q: zero updated_at", id)
	}

	res, err := db.Exec(ctx,
		"UPDATE notes SET revision = $1, updated_at = $2, title = $3 "+
			"WHERE id = $4 AND revision = $5 AND render_status = 'rendering' AND deleted_at IS NULL",
		revision, timeValue(updatedAt), title, id, oldRevision)
	if err != nil {
		return false, fmt.Errorf("store: sync revision %q: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: sync revision %q: %w", id, err)
	}
	return affected > 0, nil
}

// RenderState is the render state of one note, as the editor polls it after a
// save. RenderedRevision is -1 when no artifact has ever been built.
type RenderState struct {
	Status           string
	RenderedRevision int
	RenderError      string
}

// RenderStateByID reads the render columns for one note. A missing row returns
// ErrNotFound so the caller can answer 404 rather than inventing "queued".
func (db *DB) RenderStateByID(ctx context.Context, id string) (RenderState, error) {
	var (
		status   string
		rendered sql.NullInt64
		message  sql.NullString
	)
	err := db.QueryRowContext(ctx,
		"SELECT render_status, rendered_revision, render_error FROM notes WHERE id = $1", id).
		Scan(&status, &rendered, &message)
	if errors.Is(err, sql.ErrNoRows) {
		return RenderState{}, ErrNotFound
	}
	if err != nil {
		return RenderState{}, fmt.Errorf("store: render state %q: %w", id, err)
	}
	state := RenderState{Status: status, RenderedRevision: -1, RenderError: message.String}
	if rendered.Valid {
		state.RenderedRevision = int(rendered.Int64)
	}
	return state, nil
}
