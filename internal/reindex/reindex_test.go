package reindex_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"notebook/internal/note"
	"notebook/internal/reindex"
	"notebook/internal/store"
)

const testUser = "u-0123456789abcdef"

func fixedTime() time.Time {
	return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
}

func openDB(t *testing.T, dir string) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(dir, "notebook.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func writeNote(t *testing.T, dataDir, userID, id string, rev int, deleted *time.Time, body string) string {
	t.Helper()
	var (
		dir string
		err error
	)
	if deleted == nil {
		dir, err = note.NoteDir(dataDir, userID, id)
	} else {
		dir, err = note.TrashDir(dataDir, userID, id)
	}
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "note.md")
	now := fixedTime()
	doc := note.Doc{Front: note.Front{
		ID: id, Title: "标题", Owner: userID,
		CreatedAt: now, UpdatedAt: now.Add(time.Duration(rev) * time.Minute),
		Revision: rev, DeletedAt: deleted,
	}, Body: body}
	if _, err := note.WriteAtomic(path, doc); err != nil {
		t.Fatalf("write note: %v", err)
	}
	return path
}

func TestRunRebuildsFromFrontMatterIncludingTrash(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := openDB(t, dir)

	liveID := note.NewID()
	trashID := note.NewID()
	body := "# 标题\n\n正文 **bold** and [link](https://example.com)\n\n```mermaid\ngraph TD;\n```\n"
	writeNote(t, dir, testUser, liveID, 3, nil, body)
	deletedAt := fixedTime().Add(-24 * time.Hour)
	writeNote(t, dir, testUser, trashID, 2, &deletedAt, "gone **note**")

	st, err := reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if st.Scanned != 2 || st.Inserted != 2 || st.Updated != 0 || st.Deleted != 0 || st.SkippedInvalid != 0 || st.Trashed != 1 {
		t.Fatalf("stats = %+v", st)
	}

	rows, err := db.AllNotes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	byID := map[string]store.IndexRow{}
	for _, r := range rows {
		byID[r.ID] = r
	}
	live, ok := byID[liveID]
	if !ok {
		t.Fatalf("live note missing from index")
	}
	if live.DeletedAt != nil || !live.HasMermaid || live.Revision != 3 || live.UserID != testUser {
		t.Fatalf("live row = %+v", live)
	}
	for _, want := range []string{"标题", "正文 bold", "link", "graph TD;"} {
		if !strings.Contains(live.BodyText, want) {
			t.Fatalf("body_text %q missing %q", live.BodyText, want)
		}
	}
	if strings.Contains(live.BodyText, "**") || strings.Contains(live.BodyText, "](") {
		t.Fatalf("body_text still contains markdown: %q", live.BodyText)
	}
	if trash, ok := byID[trashID]; !ok || trash.DeletedAt == nil || trash.UserID != testUser {
		t.Fatalf("trash row = %+v (ok=%v)", trash, ok)
	}

	// Idempotent: the second pass finds nothing to write.
	st, err = reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Inserted != 0 || st.Updated != 0 || st.Deleted != 0 || st.SkippedInvalid != 0 || st.Scanned != 2 || st.Trashed != 1 {
		t.Fatalf("second stats = %+v", st)
	}
}

func TestRunDeletesRowWhoseDirectoryVanished(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := openDB(t, dir)
	id := note.NewID()
	path := writeNote(t, dir, testUser, id, 1, nil, "body")
	if _, err := reindex.Run(ctx, dir, db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NoteByID(ctx, id); err != nil {
		t.Fatalf("row missing after first run: %v", err)
	}

	if err := os.RemoveAll(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	st, err := reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Deleted != 1 || st.Scanned != 0 {
		t.Fatalf("stats = %+v", st)
	}
	if _, err := db.NoteByID(ctx, id); err == nil {
		t.Fatal("row survived a vanished directory")
	}
	st, err = reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Deleted != 0 || st.Inserted != 0 || st.Updated != 0 {
		t.Fatalf("second stats = %+v", st)
	}
}

func TestRunQueuesDriftedRenders(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := openDB(t, dir)
	id := note.NewID()
	writeNote(t, dir, testUser, id, 2, nil, "body")
	if _, err := reindex.Run(ctx, dir, db); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec(ctx, `UPDATE notes SET rendered_revision = 1, render_status = 'ready' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := reindex.Run(ctx, dir, db); err != nil {
		t.Fatal(err)
	}
	if got := renderStatus(t, db, id); got != "queued" {
		t.Fatalf("render_status = %q, want queued", got)
	}

	if _, err := db.Exec(ctx, `UPDATE notes SET rendered_revision = 2, render_status = 'ready' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := reindex.Run(ctx, dir, db); err != nil {
		t.Fatal(err)
	}
	if got := renderStatus(t, db, id); got != "ready" {
		t.Fatalf("render_status = %q, want ready (no drift)", got)
	}
}

func TestRunSkipsFrontMatterDisagreement(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := openDB(t, dir)
	pathID := note.NewID()
	otherID := note.NewID()
	dirOfNote, err := note.NoteDir(dir, testUser, pathID)
	if err != nil {
		t.Fatal(err)
	}
	now := fixedTime()
	doc := note.Doc{Front: note.Front{ID: otherID, Title: "x", Owner: testUser, CreatedAt: now, UpdatedAt: now, Revision: 1}, Body: "body"}
	if _, err := note.WriteAtomic(filepath.Join(dirOfNote, "note.md"), doc); err != nil {
		t.Fatal(err)
	}

	st, err := reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.SkippedInvalid != 1 || st.Inserted != 0 {
		t.Fatalf("stats = %+v", st)
	}
	rows, err := db.AllNotes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("rows = %d, want 0 (guessing is forbidden)", len(rows))
	}
}

func TestRunSkipsTrashWithoutDeletedAt(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := openDB(t, dir)
	id := note.NewID()
	livePath := writeNote(t, dir, testUser, id, 1, nil, "body")
	trashDir, err := note.TrashDir(dir, testUser, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(trashDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Dir(livePath), trashDir); err != nil {
		t.Fatal(err)
	}
	st, err := reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.SkippedInvalid != 1 || st.Trashed != 0 || st.Inserted != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := openDB(t, dir)
	id := note.NewID()
	writeNote(t, dir, testUser, id, 1, nil, "body")
	st, err := reindex.RunWithOptions(ctx, dir, db, reindex.Options{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if st.Inserted != 1 {
		t.Fatalf("stats = %+v", st)
	}
	if rows, err := db.AllNotes(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("dry run wrote rows: %d, %v", len(rows), err)
	}
}

func renderStatus(t *testing.T, db *store.DB, id string) string {
	t.Helper()
	var status string
	if err := db.QueryRow(`SELECT render_status FROM notes WHERE id = ?`, id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}
