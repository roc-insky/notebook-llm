package reindex_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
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
	"notebook/internal/testpg"
)

const testUser = "u-0123456789abcdef"

func fixedTime() time.Time {
	return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
}

func openDB(t *testing.T, _ string) *store.DB {
	t.Helper()
	return testpg.Open(t)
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

	if _, err := db.Exec(ctx, `UPDATE notes SET rendered_revision = 1, render_status = 'ready' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := reindex.Run(ctx, dir, db); err != nil {
		t.Fatal(err)
	}
	if got := renderStatus(t, db, id); got != "queued" {
		t.Fatalf("render_status = %q, want queued", got)
	}

	if _, err := db.Exec(ctx, `UPDATE notes SET rendered_revision = 2, render_status = 'ready' WHERE id = $1`, id); err != nil {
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
	if err := db.QueryRow(`SELECT render_status FROM notes WHERE id = $1`, id).Scan(&status); err != nil {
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
	if err := db.QueryRow("SELECT rendered_revision FROM notes WHERE id = $1", id).Scan(&rendered); err != nil {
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
		if err := db.QueryRow("SELECT render_status, rendered_revision FROM notes WHERE id = $1", id).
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

// writeLegacyTaggedNote writes a note.md whose front matter still carries the
// retired tagIds key, mimicking a file written by an older server.
func writeLegacyTaggedNote(t *testing.T, dataDir, userID, id string, rev int, tagIDs []string, body string) string {
	t.Helper()
	path := writeNote(t, dataDir, userID, id, rev, nil, body)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read note: %v", err)
	}
	const opening = "---\n"
	if !strings.HasPrefix(string(data), opening) {
		t.Fatalf("note %s has no opening front-matter delimiter", path)
	}
	rel := data[len(opening):]
	closeAt := bytes.Index(rel, []byte("\n---\n"))
	if closeAt < 0 {
		t.Fatalf("note %s has no closing front-matter delimiter", path)
	}
	end := len(opening) + closeAt
	var b strings.Builder
	b.Write(data[:end])
	b.WriteString("\ntagIds:")
	for _, tagID := range tagIDs {
		b.WriteString("\n  - ")
		b.WriteString(tagID)
	}
	b.Write(data[end:])
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("rewrite legacy note: %v", err)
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

// TestReindexIgnoresFileTagsAndKeepsStoredLinks proves note_tags is
// authoritative: reindex never reads tagIds from files, never creates or
// clears links, and keeps stored links across inserts, updates, and tag-only
// file edits.
func TestReindexIgnoresFileTagsAndKeepsStoredLinks(t *testing.T) {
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
	b1 := note.NewID()
	// Files carry legacy tag IDs, including a dangling ID and another
	// account's tag; none of them may become links.
	writeLegacyTaggedNote(t, dir, "u-alice", n1, 1, []string{aliceWork.ID, "01JUNK", bobWork.ID}, "alpha body")
	writeLegacyTaggedNote(t, dir, "u-alice", n2, 1, []string{aliceHome.ID}, "beta body")
	writeLegacyTaggedNote(t, dir, "u-bob", b1, 1, []string{bobWork.ID, aliceWork.ID}, "bob body")

	st, err := reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if st.Scanned != 3 || st.Inserted != 3 || st.Updated != 0 || st.Deleted != 0 || st.KeptTagged != 0 {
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
	for _, id := range []string{n1, n2, b1} {
		if len(rows[id].TagIDs) != 0 {
			t.Fatalf("reindex created links for %s from legacy file tags: %v", id, rows[id].TagIDs)
		}
	}

	// Reindex never touches the durable tag catalog.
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

	// Store authoritative links directly.
	for id, ids := range map[string][]string{
		n1: {aliceWork.ID},
		n2: {aliceHome.ID},
	} {
		if err := db.ReplaceNoteTags(ctx, "u-alice", id, ids); err != nil {
			t.Fatalf("ReplaceNoteTags %s: %v", id, err)
		}
	}
	if err := db.ReplaceNoteTags(ctx, "u-bob", b1, []string{bobWork.ID}); err != nil {
		t.Fatalf("ReplaceNoteTags b1: %v", err)
	}

	// A second pass with unchanged files writes nothing and keeps the links.
	st, err = reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Scanned != 3 || st.Inserted != 0 || st.Updated != 0 || st.Deleted != 0 || st.KeptTagged != 0 {
		t.Fatalf("second stats = %+v", st)
	}
	rows = rowsByID()
	if !sameTagSet(rows[n1].TagIDs, []string{aliceWork.ID}) ||
		!sameTagSet(rows[n2].TagIDs, []string{aliceHome.ID}) ||
		!sameTagSet(rows[b1].TagIDs, []string{bobWork.ID}) {
		t.Fatalf("links after idempotent pass: n1=%v n2=%v b1=%v", rows[n1].TagIDs, rows[n2].TagIDs, rows[b1].TagIDs)
	}

	// A tag-only edit in the file (same revision, same body) is invisible to
	// reindex and must not change the stored links.
	writeLegacyTaggedNote(t, dir, "u-alice", n1, 1, []string{aliceHome.ID}, "alpha body")
	st, err = reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Updated != 0 || st.Deleted != 0 || st.Inserted != 0 {
		t.Fatalf("tag-only edit stats = %+v, want no writes", st)
	}
	if got := rowsByID()[n1].TagIDs; !sameTagSet(got, []string{aliceWork.ID}) {
		t.Fatalf("tag-only file edit changed links: %v", got)
	}

	// A body edit updates the row (and still reads no tags): the stored links
	// survive even though the file names another tag.
	writeLegacyTaggedNote(t, dir, "u-alice", n1, 1, []string{aliceHome.ID}, "alpha body changed")
	st, err = reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Updated != 1 {
		t.Fatalf("body edit stats = %+v, want Updated 1", st)
	}
	rows = rowsByID()
	if !sameTagSet(rows[n1].TagIDs, []string{aliceWork.ID}) {
		t.Fatalf("body reindex changed links: %v", rows[n1].TagIDs)
	}

	// A brand-new file is inserted without links even when it carries legacy
	// tagIds.
	n3 := note.NewID()
	writeLegacyTaggedNote(t, dir, "u-alice", n3, 1, []string{aliceWork.ID}, "gamma body")
	st, err = reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Scanned != 4 || st.Inserted != 1 {
		t.Fatalf("insert stats = %+v", st)
	}
	rows = rowsByID()
	if len(rows[n3].TagIDs) != 0 {
		t.Fatalf("new note got links from legacy file tags: %v", rows[n3].TagIDs)
	}
}

// TestReindexKeepsTaggedRowsWhoseFilesVanished proves reindex does not delete
// a note row that still owns note_tags links: it counts it as kept-tagged, and
// dry-run predicts the same count without writing. Only unlinked vanished rows
// are deleted.
func TestReindexKeepsTaggedRowsWhoseFilesVanished(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := openDB(t, dir)
	if err := db.CreateUser(ctx, store.User{ID: "u-alice", Username: "alice", Hash: "hash", Role: store.RoleUser}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	work, err := db.CreateTag(ctx, "u-alice", "Work")
	if err != nil {
		t.Fatal(err)
	}
	n1 := note.NewID()
	n2 := note.NewID()
	n3 := note.NewID()
	writeNote(t, dir, "u-alice", n1, 1, nil, "linked, file removed")
	writeNote(t, dir, "u-alice", n2, 1, nil, "unlinked, file removed")
	writeNote(t, dir, "u-alice", n3, 1, nil, "still on disk")
	if _, err := reindex.Run(ctx, dir, db); err != nil {
		t.Fatal(err)
	}
	if err := db.ReplaceNoteTags(ctx, "u-alice", n1, []string{work.ID}); err != nil {
		t.Fatalf("ReplaceNoteTags n1: %v", err)
	}
	if err := db.ReplaceNoteTags(ctx, "u-alice", n3, []string{work.ID}); err != nil {
		t.Fatalf("ReplaceNoteTags n3: %v", err)
	}
	for _, id := range []string{n1, n2} {
		parent, err := note.NoteDir(dir, "u-alice", id)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(parent); err != nil {
			t.Fatal(err)
		}
	}

	st, err := reindex.RunWithOptions(ctx, dir, db, reindex.Options{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if st.Scanned != 1 || st.Deleted != 1 || st.KeptTagged != 1 {
		t.Fatalf("dry-run stats = %+v, want Scanned 1 Deleted 1 KeptTagged 1", st)
	}
	if _, err := db.NoteByID(ctx, n1); err != nil {
		t.Fatalf("dry run removed linked row n1: %v", err)
	}
	if _, err := db.NoteByID(ctx, n2); err != nil {
		t.Fatalf("dry run removed unlinked row n2: %v", err)
	}

	st, err = reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Scanned != 1 || st.Deleted != 1 || st.KeptTagged != 1 {
		t.Fatalf("real run stats = %+v, want Scanned 1 Deleted 1 KeptTagged 1", st)
	}
	row, err := db.NoteByID(ctx, n1)
	if err != nil {
		t.Fatalf("real run removed linked row n1: %v", err)
	}
	if !sameTagSet(row.TagIDs, []string{work.ID}) {
		t.Fatalf("n1 links after kept pass = %v", row.TagIDs)
	}
	if _, err := db.NoteByID(ctx, n2); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unlinked vanished row survived: %v", err)
	}
	id3, err := db.NoteByID(ctx, n3)
	if err != nil || !sameTagSet(id3.TagIDs, []string{work.ID}) {
		t.Fatalf("n3 after reindex = %+v, %v", id3, err)
	}

	// The kept row stays kept on every later pass until its links go away.
	st, err = reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Deleted != 0 || st.KeptTagged != 1 || st.Inserted != 0 || st.Updated != 0 {
		t.Fatalf("second pass stats = %+v", st)
	}
	if _, err := db.NoteByID(ctx, n1); err != nil {
		t.Fatalf("n1 missing after second pass: %v", err)
	}

	// Once the links are cleared the vanished row is ordinary and deleted.
	if err := db.ReplaceNoteTags(ctx, "u-alice", n1, nil); err != nil {
		t.Fatalf("clear links: %v", err)
	}
	st, err = reindex.Run(ctx, dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if st.Deleted != 1 || st.KeptTagged != 0 {
		t.Fatalf("after clearing links stats = %+v, want Deleted 1 KeptTagged 0", st)
	}
	if _, err := db.NoteByID(ctx, n1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unlinked vanished row survived: %v", err)
	}
}
