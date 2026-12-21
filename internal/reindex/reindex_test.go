package reindex_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"notebook/internal/note"
	"notebook/internal/reindex"
	"notebook/internal/render"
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

// TestRunQueuesRenderWhenBodyChangesWithoutRevisionBump is review item 3: an
// edit that changes body_text but leaves the front-matter revision alone must
// still invalidate the artifact. QueueStaleRenders compares rendered_revision
// with revision (and also picks up failed rows), so without this the page stays
// stale forever.
func TestRunQueuesRenderWhenBodyChangesWithoutRevisionBump(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := openDB(t, dir)
	id := note.NewID()
	path := writeNote(t, dir, testUser, id, 1, nil, "alpha body")
	if _, err := reindex.Run(ctx, dir, db); err != nil {
		t.Fatal(err)
	}

	// Let the worker produce the artifact for revision 1, exactly as serve does.
	w := render.NewWorker(db, nil, dir)
	runWorkerUntil(t, w, db, id, 1)
	artifact := filepath.Join(filepath.Dir(path), "index.html")
	before, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatalf("read artifact: %v", err)
	}
	if !strings.Contains(string(before), "alpha body") {
		t.Fatalf("artifact does not contain the first body:\n%s", before)
	}

	// Same revision, new text: only body_text differs.
	writeNote(t, dir, testUser, id, 1, nil, "beta body")
	st, err := reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Updated != 1 {
		t.Fatalf("stats = %+v, want the body edit to update the row", st)
	}
	if got := renderStatus(t, db, id); got != "queued" {
		t.Fatalf("render_status = %q, want queued after a body edit", got)
	}
	var rendered sql.NullInt64
	if err := db.QueryRow("SELECT rendered_revision FROM notes WHERE id = ?", id).Scan(&rendered); err != nil {
		t.Fatal(err)
	}
	if rendered.Valid {
		t.Fatalf("rendered_revision = %d, want NULL after the body edit", rendered.Int64)
	}

	// And the worker converges on the new text instead of keeping the old page.
	runWorkerUntil(t, w, db, id, 1)
	after, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatalf("read artifact: %v", err)
	}
	if !strings.Contains(string(after), "beta body") {
		t.Fatalf("artifact still serves the old body:\n%s", after)
	}
	if sha256.Sum256(before) == sha256.Sum256(after) {
		t.Fatal("artifact bytes did not change after the body edit")
	}
}

// TestRunSkipsLiveNoteThatClaimsDeletedAt is review item 10: a note.md under
// notes/ that carries deletedAt contradicts the tree layout. Indexing it would
// hide a live note from every listing while its files stay in the live tree, so
// the pass reports it as misplaced and leaves it alone.
func TestRunSkipsLiveNoteThatClaimsDeletedAt(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := openDB(t, dir)
	id := note.NewID()
	noteDir, err := note.NoteDir(dir, testUser, id)
	if err != nil {
		t.Fatal(err)
	}
	now := fixedTime()
	deletedAt := now.Add(-time.Hour)
	doc := note.Doc{Front: note.Front{
		ID: id, Title: "t", Owner: testUser, CreatedAt: now, UpdatedAt: now,
		Revision: 1, DeletedAt: &deletedAt,
	}, Body: "body"}
	if _, err := note.WriteAtomic(filepath.Join(noteDir, "note.md"), doc); err != nil {
		t.Fatal(err)
	}

	st, err := reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Misplaced != 1 || st.Inserted != 0 || st.Scanned != 1 {
		t.Fatalf("stats = %+v, want the misplaced live note to be skipped", st)
	}
	rows, err := db.AllNotes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("rows = %d, want 0 (a misplaced note is not indexed)", len(rows))
	}
}

// runWorkerUntil starts the real worker, waits for the note to become ready at
// rev, and stops it again.
func runWorkerUntil(t *testing.T, w *render.Worker, db *store.DB, id string, rev int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		var rendered sql.NullInt64
		if err := db.QueryRow("SELECT render_status, rendered_revision FROM notes WHERE id = ?", id).
			Scan(&status, &rendered); err != nil {
			t.Fatal(err)
		}
		if status == "ready" && rendered.Valid && int(rendered.Int64) == rev {
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not stop after cancellation")
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("worker never reached ready at revision %d", rev)
}

func writeTaggedNote(t *testing.T, dataDir, userID, id string, rev int, tagIDs []string, body string) string {
	t.Helper()
	dir, err := note.NoteDir(dataDir, userID, id)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "note.md")
	now := fixedTime()
	doc := note.Doc{Front: note.Front{
		ID: id, Title: "标题", Owner: userID,
		CreatedAt: now, UpdatedAt: now.Add(time.Duration(rev) * time.Minute),
		Revision: rev, TagIDs: tagIDs,
	}, Body: body}
	if _, err := note.WriteAtomic(path, doc); err != nil {
		t.Fatalf("write note: %v", err)
	}
	return path
}

func sameTagSet(got, want []string) bool {
	a := append([]string(nil), got...)
	b := append([]string(nil), want...)
	sort.Strings(a)
	sort.Strings(b)
	return slices.Equal(a, b)
}

func TestReindexTags(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := openDB(t, dir)
	for _, u := range []store.User{
		{ID: "u-alice", Username: "alice", Hash: "hash", Role: store.RoleUser},
		{ID: "u-bob", Username: "bob", Hash: "hash", Role: store.RoleUser},
	} {
		if err := db.CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser %s: %v", u.ID, err)
		}
	}
	aliceWork, err := db.CreateTag(ctx, "u-alice", "Work")
	if err != nil {
		t.Fatal(err)
	}
	aliceHome, err := db.CreateTag(ctx, "u-alice", "Home")
	if err != nil {
		t.Fatal(err)
	}
	aliceUnused, err := db.CreateTag(ctx, "u-alice", "Unused")
	if err != nil {
		t.Fatal(err)
	}
	bobWork, err := db.CreateTag(ctx, "u-bob", "Work")
	if err != nil {
		t.Fatal(err)
	}

	n1 := note.NewID()
	n2 := note.NewID()
	n3 := note.NewID()
	b1 := note.NewID()
	// n1 has a dangling ID and bob's tag ID: both must be ignored, while the
	// owner's tag is indexed. b1 carries alice's tag ID, which bob cannot index.
	writeTaggedNote(t, dir, "u-alice", n1, 1, []string{aliceWork.ID, "01JUNK", bobWork.ID}, "alpha body")
	writeTaggedNote(t, dir, "u-alice", n2, 1, []string{aliceHome.ID}, "beta body")
	writeTaggedNote(t, dir, "u-bob", b1, 1, []string{bobWork.ID, aliceWork.ID}, "bob body")

	st, err := reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if st.Scanned != 3 || st.Inserted != 3 || st.Updated != 0 || st.Deleted != 0 {
		t.Fatalf("first stats = %+v", st)
	}

	rowsByID := func() map[string]store.IndexRow {
		t.Helper()
		rows, err := db.AllNotes(ctx)
		if err != nil {
			t.Fatalf("AllNotes: %v", err)
		}
		out := make(map[string]store.IndexRow, len(rows))
		for _, r := range rows {
			out[r.ID] = r
		}
		return out
	}
	rows := rowsByID()
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	if !sameTagSet(rows[n1].TagIDs, []string{aliceWork.ID}) {
		t.Fatalf("n1 TagIDs = %v, want only aliceWork", rows[n1].TagIDs)
	}
	if !sameTagSet(rows[n2].TagIDs, []string{aliceHome.ID}) {
		t.Fatalf("n2 TagIDs = %v, want aliceHome", rows[n2].TagIDs)
	}
	if !sameTagSet(rows[b1].TagIDs, []string{bobWork.ID}) {
		t.Fatalf("b1 TagIDs = %v, want only bobWork (alice's tag must not index)", rows[b1].TagIDs)
	}

	// Reindex never touches the durable tag catalog: unused tags stay, names
	// stay, and IDs stay.
	aliceTags, err := db.ListTags(ctx, "u-alice", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(aliceTags) != 3 {
		t.Fatalf("alice catalog = %+v, want 3 tags", aliceTags)
	}
	if got, err := db.GetTag(ctx, "u-alice", aliceUnused.ID); err != nil || got.Name != "Unused" {
		t.Fatalf("unused tag after reindex = %+v, %v", got, err)
	}
	bobTags, err := db.ListTags(ctx, "u-bob", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(bobTags) != 1 || bobTags[0].ID != bobWork.ID {
		t.Fatalf("bob catalog = %+v", bobTags)
	}

	// A second pass sees the same effective links despite the junk IDs in the
	// file, so it is idempotent.
	st, err = reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Scanned != 3 || st.Inserted != 0 || st.Updated != 0 || st.Deleted != 0 {
		t.Fatalf("second stats = %+v", st)
	}

	// Same revision, wrong derived relation: reindex repairs it.
	if _, err := db.Exec(ctx, "DELETE FROM note_tags WHERE note_id = ?", n1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO note_tags (user_id, note_id, tag_id) VALUES (?, ?, ?)",
		"u-alice", n1, aliceHome.ID); err != nil {
		t.Fatal(err)
	}
	st, err = reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Updated != 1 {
		t.Fatalf("wrong relation stats = %+v, want Updated 1", st)
	}
	if got := rowsByID()[n1].TagIDs; !sameTagSet(got, []string{aliceWork.ID}) {
		t.Fatalf("n1 TagIDs after repairing wrong relation = %v", got)
	}

	// Same revision, relation missing entirely: still reported and repaired.
	if _, err := db.Exec(ctx, "DELETE FROM note_tags WHERE note_id = ?", n1); err != nil {
		t.Fatal(err)
	}
	st, err = reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Updated != 1 {
		t.Fatalf("missing relation stats = %+v, want Updated 1", st)
	}
	if got := rowsByID()[n1].TagIDs; !sameTagSet(got, []string{aliceWork.ID}) {
		t.Fatalf("n1 TagIDs after repairing missing relation = %v", got)
	}

	// A tag-only edit at the same revision: n1 now points at aliceHome, and a
	// new note n3 points at aliceWork. Dry-run reports both but writes nothing.
	writeTaggedNote(t, dir, "u-alice", n1, 1, []string{aliceHome.ID}, "alpha body")
	writeTaggedNote(t, dir, "u-alice", n3, 1, []string{aliceWork.ID}, "gamma body")
	st, err = reindex.RunWithOptions(ctx, dir, db, reindex.Options{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if st.Scanned != 4 || st.Updated != 1 || st.Inserted != 1 {
		t.Fatalf("dry-run stats = %+v, want Updated 1 Inserted 1", st)
	}
	rows = rowsByID()
	if !sameTagSet(rows[n1].TagIDs, []string{aliceWork.ID}) {
		t.Fatalf("dry run changed n1 TagIDs = %v", rows[n1].TagIDs)
	}
	if _, ok := rows[n3]; ok {
		t.Fatal("dry run inserted n3")
	}
	if got, err := db.GetTag(ctx, "u-alice", aliceUnused.ID); err != nil || got.Name != "Unused" {
		t.Fatalf("dry run changed catalog: %+v, %v", got, err)
	}

	// Real run applies the tag-only update and the insert, still preserving
	// the catalog.
	st, err = reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Scanned != 4 || st.Updated != 1 || st.Inserted != 1 || st.Deleted != 0 {
		t.Fatalf("real run stats = %+v, want Updated 1 Inserted 1", st)
	}
	rows = rowsByID()
	if !sameTagSet(rows[n1].TagIDs, []string{aliceHome.ID}) {
		t.Fatalf("n1 TagIDs after tag-only edit = %v, want aliceHome", rows[n1].TagIDs)
	}
	if !sameTagSet(rows[n3].TagIDs, []string{aliceWork.ID}) {
		t.Fatalf("n3 TagIDs = %v, want aliceWork", rows[n3].TagIDs)
	}
	aliceTags, err = db.ListTags(ctx, "u-alice", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(aliceTags) != 3 {
		t.Fatalf("alice catalog after real run = %+v, want 3 tags", aliceTags)
	}
	for _, want := range []store.Tag{aliceWork, aliceHome, aliceUnused} {
		got, err := db.GetTag(ctx, "u-alice", want.ID)
		if err != nil || got.Name != want.Name {
			t.Fatalf("catalog tag %s after reindex = %+v, %v", want.ID, got, err)
		}
	}

	// The third pass is idempotent again.
	st, err = reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Scanned != 4 || st.Inserted != 0 || st.Updated != 0 || st.Deleted != 0 {
		t.Fatalf("post-edit idempotent stats = %+v", st)
	}
}
