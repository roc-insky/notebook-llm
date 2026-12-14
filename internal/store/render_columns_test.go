package store_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"notebook/internal/store"
)

const syncTestNoteID = "01J2K3M4N5P6Q7R8S9T0V1W2X3"

// seedRenderingNote inserts a note row already claimed by a render worker at
// the given revision. renderedRevision, when non-zero, is set as the last good
// artifact so the test can prove the sync leaves it alone.
func seedRenderingNote(t *testing.T, db *store.DB, revision, renderedRevision int) {
	t.Helper()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	if err := db.UpsertNote(context.Background(), store.Note{
		ID:        syncTestNoteID,
		UserID:    "u1",
		Title:     "old title",
		CreatedAt: now,
		UpdatedAt: now,
		Revision:  revision,
	}); err != nil {
		t.Fatalf("UpsertNote: %v", err)
	}
	var rendered any
	if renderedRevision > 0 {
		rendered = renderedRevision
	}
	if _, err := db.Exec(context.Background(),
		"UPDATE notes SET render_status = 'rendering', render_started_at = ?, rendered_revision = ? WHERE id = ?",
		now.Format(time.RFC3339), rendered, syncTestNoteID); err != nil {
		t.Fatalf("mark rendering: %v", err)
	}
}

func syncTestRenderColumns(t *testing.T, db *store.DB) (status string, rendered sql.NullInt64) {
	t.Helper()
	if err := db.QueryRowContext(context.Background(),
		"SELECT render_status, rendered_revision FROM notes WHERE id = ?", syncTestNoteID).
		Scan(&status, &rendered); err != nil {
		t.Fatalf("read render columns: %v", err)
	}
	return status, rendered
}

// TestSyncRevisionFromFileAppliesWhileRendering is the normal repair: the file
// won, the row is still rendering at the claimed revision, so the index adopts
// the file's revision, updated_at and title without touching the artifact that
// is already on disk.
func TestSyncRevisionFromFileAppliesWhileRendering(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	seedRenderingNote(t, db, 1, 1)

	later := time.Date(2026, 12, 14, 10, 2, 0, 0, time.UTC)
	ok, err := db.SyncRevisionFromFile(ctx, syncTestNoteID, 1, 3, later, "new title")
	if err != nil {
		t.Fatalf("SyncRevisionFromFile: %v", err)
	}
	if !ok {
		t.Fatal("sync was refused for a rendering row at the claimed revision")
	}

	n, err := db.NoteByID(ctx, syncTestNoteID)
	if err != nil {
		t.Fatalf("NoteByID: %v", err)
	}
	if n.Revision != 3 {
		t.Fatalf("revision = %d, want 3", n.Revision)
	}
	if n.Title != "new title" {
		t.Fatalf("title = %q, want %q", n.Title, "new title")
	}
	if !n.UpdatedAt.Equal(later) {
		t.Fatalf("updated_at = %v, want %v", n.UpdatedAt, later)
	}
	status, rendered := syncTestRenderColumns(t, db)
	if status != "rendering" {
		t.Fatalf("render_status = %q, want rendering (the caller requeues)", status)
	}
	if !rendered.Valid || rendered.Int64 != 1 {
		t.Fatalf("rendered_revision = %+v, want the last good artifact 1", rendered)
	}
}

// TestSyncRevisionFromFileRefusesMovedRow is the Task 10/5 safety guard: once
// the row left (revision, rendering), the sync must not clobber the winner.
func TestSyncRevisionFromFileRefusesMovedRow(t *testing.T) {
	t.Run("revision moved", func(t *testing.T) {
		db := openTestDB(t)
		ctx := context.Background()
		seedRenderingNote(t, db, 1, 0)
		later := time.Date(2026, 12, 14, 10, 3, 0, 0, time.UTC)
		if err := db.UpsertNote(ctx, store.Note{
			ID: syncTestNoteID, UserID: "u1", Title: "concurrent save",
			CreatedAt: later, UpdatedAt: later, Revision: 2,
		}); err != nil {
			t.Fatalf("UpsertNote: %v", err)
		}

		ok, err := db.SyncRevisionFromFile(ctx, syncTestNoteID, 1, 3, later, "stale title")
		if err != nil {
			t.Fatalf("SyncRevisionFromFile: %v", err)
		}
		if ok {
			t.Fatal("sync overwrote a row whose revision had moved")
		}
		n, err := db.NoteByID(ctx, syncTestNoteID)
		if err != nil {
			t.Fatalf("NoteByID: %v", err)
		}
		if n.Revision != 2 || n.Title != "concurrent save" {
			t.Fatalf("row = rev %d title %q, want the concurrent save", n.Revision, n.Title)
		}
	})

	t.Run("no longer rendering", func(t *testing.T) {
		db := openTestDB(t)
		ctx := context.Background()
		seedRenderingNote(t, db, 1, 0)
		if _, err := db.Exec(ctx,
			"UPDATE notes SET render_status = 'queued', render_started_at = NULL WHERE id = ?",
			syncTestNoteID); err != nil {
			t.Fatalf("requeue: %v", err)
		}

		ok, err := db.SyncRevisionFromFile(ctx, syncTestNoteID, 1, 3, time.Now().UTC(), "late title")
		if err != nil {
			t.Fatalf("SyncRevisionFromFile: %v", err)
		}
		if ok {
			t.Fatal("sync applied to a row the worker no longer owns")
		}
		if n, err := db.NoteByID(ctx, syncTestNoteID); err != nil || n.Revision != 1 {
			t.Fatalf("row = %+v, %v; want revision 1 untouched", n, err)
		}
	})
}

// TestSyncRevisionFromFileRejectsInvalidFrontMatter keeps a corrupt file from
// writing nonsense into the index: the worker counts the error against its
// retry budget instead.
func TestSyncRevisionFromFileRejectsInvalidFrontMatter(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	seedRenderingNote(t, db, 1, 0)
	now := time.Now().UTC()

	if _, err := db.SyncRevisionFromFile(ctx, syncTestNoteID, 1, 0, now, "zero revision"); err == nil {
		t.Fatal("sync accepted revision 0")
	}
	if _, err := db.SyncRevisionFromFile(ctx, syncTestNoteID, 1, 2, time.Time{}, "zero time"); err == nil {
		t.Fatal("sync accepted a zero updated_at")
	}
	if _, err := db.SyncRevisionFromFile(ctx, "", 1, 2, now, "no id"); err == nil {
		t.Fatal("sync accepted an empty id")
	}
	if n, err := db.NoteByID(ctx, syncTestNoteID); err != nil || n.Revision != 1 {
		t.Fatalf("row = %+v, %v; want revision 1 untouched", n, err)
	}
}

// TestUpsertNoteRequeuesFailedRenderOnNewRevision is the fix for the dead end
// where a single failed render (bad chromium path, for instance) stuck a note
// forever: the rendered artifact was old, the row said "failed", and only a
// manual API call could ever reset it. A save is a new input, so it must queue
// the new revision and clear the recorded failure.
func TestUpsertNoteRequeuesFailedRenderOnNewRevision(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	if err := db.UpsertNote(ctx, store.Note{
		ID: syncTestNoteID, UserID: "u1", Title: "t", CreatedAt: now, UpdatedAt: now, Revision: 1,
	}); err != nil {
		t.Fatalf("UpsertNote rev1: %v", err)
	}
	if _, err := db.Exec(ctx,
		"UPDATE notes SET render_status = 'failed', render_error = 'boom', "+
			"render_started_at = ?, rendered_revision = 1 WHERE id = ?",
		now.Format(time.RFC3339), syncTestNoteID); err != nil {
		t.Fatalf("mark failed: %v", err)
	}

	later := now.Add(time.Minute)
	if err := db.UpsertNote(ctx, store.Note{
		ID: syncTestNoteID, UserID: "u1", Title: "t2", CreatedAt: now, UpdatedAt: later, Revision: 2,
	}); err != nil {
		t.Fatalf("UpsertNote rev2: %v", err)
	}

	var status string
	var errText, started sql.NullString
	var rendered sql.NullInt64
	if err := db.QueryRowContext(ctx,
		"SELECT render_status, render_error, render_started_at, rendered_revision FROM notes WHERE id = ?",
		syncTestNoteID).Scan(&status, &errText, &started, &rendered); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if status != "queued" {
		t.Fatalf("render_status = %q, want queued after a new revision", status)
	}
	if errText.Valid || started.Valid {
		t.Fatalf("error/started = %v/%v, want both cleared", errText, started)
	}
	if !rendered.Valid || rendered.Int64 != 1 {
		t.Fatalf("rendered_revision = %+v, want the last good artifact kept at 1", rendered)
	}

	// A same-revision upsert (reindex replaying the same file) must not disturb
	// a row the worker owns.
	if _, err := db.Exec(ctx, "UPDATE notes SET render_status = 'rendering' WHERE id = ?", syncTestNoteID); err != nil {
		t.Fatalf("mark rendering: %v", err)
	}
	if err := db.UpsertNote(ctx, store.Note{
		ID: syncTestNoteID, UserID: "u1", Title: "t2", CreatedAt: now, UpdatedAt: later, Revision: 2,
	}); err != nil {
		t.Fatalf("UpsertNote same revision: %v", err)
	}
	if status, _ = syncTestRenderColumns(t, db); status != "rendering" {
		t.Fatalf("render_status = %q, want rendering untouched by a same-revision upsert", status)
	}
}

// TestQueueStaleRendersRequeuesFailedRows is the CLI repair path behind C1:
// while the service holds the data directory lock, the only way to rescue a
// note whose render failed (bad chromium path, a crash mid-render) is
// `notebook render -stale`, and that has to notice failed rows even when the
// artifact is at the current revision. Without this the row stays failed
// forever and the reader keeps seeing the fix-it page.
func TestQueueStaleRendersRequeuesFailedRows(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	if err := db.UpsertNote(ctx, store.Note{
		ID: syncTestNoteID, UserID: "u1", Title: "t", CreatedAt: now, UpdatedAt: now, Revision: 2,
	}); err != nil {
		t.Fatalf("UpsertNote: %v", err)
	}
	if _, err := db.Exec(ctx,
		"UPDATE notes SET render_status = 'failed', render_error = 'boom', "+
			"render_started_at = ?, rendered_revision = 2 WHERE id = ?",
		now.Format(time.RFC3339), syncTestNoteID); err != nil {
		t.Fatalf("mark failed: %v", err)
	}

	n, err := db.QueueStaleRenders(ctx)
	if err != nil {
		t.Fatalf("QueueStaleRenders: %v", err)
	}
	if n != 1 {
		t.Fatalf("queued %d rows, want 1 (a failed row at the current revision)", n)
	}
	var status string
	var errText, started sql.NullString
	var rendered sql.NullInt64
	if err := db.QueryRowContext(ctx,
		"SELECT render_status, render_error, render_started_at, rendered_revision FROM notes WHERE id = ?",
		syncTestNoteID).Scan(&status, &errText, &started, &rendered); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if status != "queued" {
		t.Fatalf("render_status = %q, want queued", status)
	}
	if errText.Valid || started.Valid {
		t.Fatalf("error/started = %v/%v, want both cleared", errText, started)
	}
	if !rendered.Valid || rendered.Int64 != 2 {
		t.Fatalf("rendered_revision = %+v, want the last good artifact kept at 2", rendered)
	}
}

// TestUpsertNoteSameRevisionKeepsReady pins the other half of the CASE: a
// reindex replaying an unchanged file must not push a ready note back into the
// queue, or every reindex would re-render the whole library.
func TestUpsertNoteSameRevisionKeepsReady(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	if err := db.UpsertNote(ctx, store.Note{
		ID: syncTestNoteID, UserID: "u1", Title: "t", CreatedAt: now, UpdatedAt: now, Revision: 2,
	}); err != nil {
		t.Fatalf("UpsertNote: %v", err)
	}
	if _, err := db.Exec(ctx,
		"UPDATE notes SET render_status = 'ready', rendered_revision = 2 WHERE id = ?", syncTestNoteID); err != nil {
		t.Fatalf("mark ready: %v", err)
	}
	if err := db.UpsertNote(ctx, store.Note{
		ID: syncTestNoteID, UserID: "u1", Title: "t", CreatedAt: now, UpdatedAt: now, Revision: 2,
	}); err != nil {
		t.Fatalf("UpsertNote same revision: %v", err)
	}
	var status string
	if err := db.QueryRowContext(ctx,
		"SELECT render_status FROM notes WHERE id = ?", syncTestNoteID).Scan(&status); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if status != "ready" {
		t.Fatalf("render_status = %q, want ready untouched by a same-revision upsert", status)
	}
}
