package render

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"notebook/internal/note"
	"notebook/internal/store"
	"notebook/internal/testpg"
)

// The worker tests are white-box on purpose: they drive processNext one job at
// a time so the CAS and degradation paths are deterministic, and one test runs
// the real Run loop to prove the queue converges end to end.

const (
	workerTestUser = "u1"
	workerTestNote = "01J2K3M4N5P6Q7R8S9T0V1W2X3"
)

// fakeMermaid replaces Chromium. fn may be nil, in which case every diagram
// gets a marker SVG.
type fakeMermaid struct {
	mu      sync.Mutex
	calls   int
	batches [][]string
	fn      func(ctx context.Context, srcs []string) ([]string, error)
}

func (f *fakeMermaid) RenderAll(ctx context.Context, srcs []string) ([]string, error) {
	f.mu.Lock()
	f.calls++
	f.batches = append(f.batches, append([]string(nil), srcs...))
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, srcs)
	}
	out := make([]string, len(srcs))
	for i := range srcs {
		out[i] = "<svg data-src=\"" + strconv.Itoa(i) + "\"></svg>"
	}
	return out, nil
}

func (f *fakeMermaid) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeMermaid) batchLens() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]int, len(f.batches))
	for i, b := range f.batches {
		out[i] = len(b)
	}
	return out
}

type workerEnv struct {
	t       *testing.T
	dataDir string
	db      *store.DB
	mm      *fakeMermaid
	w       *Worker
}

func newWorkerEnv(t *testing.T) *workerEnv {
	t.Helper()
	dir := t.TempDir()
	db := testpg.Open(t)
	mm := &fakeMermaid{}
	w := NewWorker(db, mm, dir)
	w.pollInterval = 5 * time.Millisecond
	return &workerEnv{t: t, dataDir: dir, db: db, mm: mm, w: w}
}

// save writes note.md and indexes it, exactly like the HTTP layer: it goes
// through store.UpsertNote, so a new revision also requeues the render.
func (f *workerEnv) save(id string, rev int, body string) {
	f.t.Helper()
	dir, err := note.NoteDir(f.dataDir, workerTestUser, id)
	if err != nil {
		f.t.Fatalf("NoteDir: %v", err)
	}
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC).Add(time.Duration(rev) * time.Second)
	doc := note.Doc{
		Front: note.Front{
			ID:        id,
			Title:     "标题 " + strconv.Itoa(rev),
			Owner:     workerTestUser,
			CreatedAt: now,
			UpdatedAt: now,
			Revision:  rev,
		},
		Body: body,
	}
	written, err := note.WriteAtomic(filepath.Join(dir, "note.md"), doc)
	if err != nil {
		f.t.Fatalf("WriteAtomic note: %v", err)
	}
	if err := f.db.UpsertNote(context.Background(), store.Note{
		ID:        written.Front.ID,
		UserID:    written.Front.Owner,
		Title:     written.Front.Title,
		CreatedAt: written.Front.CreatedAt,
		UpdatedAt: written.Front.UpdatedAt,
		Revision:  written.Front.Revision,
		BodyText:  written.Body,
		SizeBytes: int64(len(written.Body)),
	}); err != nil {
		f.t.Fatalf("UpsertNote: %v", err)
	}
}

// rewriteFile changes note.md without touching the index. It reproduces the
// reachable drift: indexNote is best-effort, so the file can be ahead of the row.
func (f *workerEnv) rewriteFile(id string, rev int, body string) {
	f.t.Helper()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC).Add(time.Duration(rev) * time.Second)
	doc := note.Doc{
		Front: note.Front{
			ID:        id,
			Title:     "标题 " + strconv.Itoa(rev),
			Owner:     workerTestUser,
			CreatedAt: now,
			UpdatedAt: now,
			Revision:  rev,
		},
		Body: body,
	}
	if _, err := note.WriteAtomic(f.notePath(id), doc); err != nil {
		f.t.Fatalf("rewrite note.md: %v", err)
	}
}

func (f *workerEnv) notePath(id string) string {
	f.t.Helper()
	dir, err := note.NoteDir(f.dataDir, workerTestUser, id)
	if err != nil {
		f.t.Fatalf("NoteDir: %v", err)
	}
	return filepath.Join(dir, "note.md")
}

func (f *workerEnv) indexPath(id string) string {
	return filepath.Join(filepath.Dir(f.notePath(id)), "index.html")
}

type renderRow struct {
	revision int
	status   string
	rendered sql.NullInt64
	errText  sql.NullString
	started  sql.NullTime
}

func (f *workerEnv) renderState(id string) renderRow {
	f.t.Helper()
	var r renderRow
	err := f.db.QueryRowContext(context.Background(),
		"SELECT revision, render_status, rendered_revision, render_error, render_started_at FROM notes WHERE id = $1", id).
		Scan(&r.revision, &r.status, &r.rendered, &r.errText, &r.started)
	if err != nil {
		f.t.Fatalf("read render row %s: %v", id, err)
	}
	return r
}

// noteMeta reads the synchronized index columns the drift repair rewrites.
func (f *workerEnv) noteMeta(id string) (revision int, title, updatedAt string) {
	f.t.Helper()
	var updated time.Time
	err := f.db.QueryRowContext(context.Background(),
		"SELECT revision, title, updated_at FROM notes WHERE id = $1", id).
		Scan(&revision, &title, &updated)
	if err != nil {
		f.t.Fatalf("read note meta %s: %v", id, err)
	}
	return revision, title, updated.UTC().Format(time.RFC3339)
}

func (f *workerEnv) index(id string) ([]byte, error) {
	return os.ReadFile(f.indexPath(id))
}

// mermaidBody is markdown with n diagrams after a text marker. Tilde fences
// keep the test source free of backticks.
func mermaidBody(marker string, n int) string {
	var b strings.Builder
	b.WriteString(marker)
	b.WriteString("\n\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "~~~mermaid\ngraph TD\n  A%d-->B%d\n~~~\n\n", i, i)
	}
	return b.String()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestWorkerDropsStaleRenderAndRequeues is the brief's scenario: a render for
// revision 1 is in flight when revision 2 is saved. The worker must discard the
// rev1 result, put the row back in the queue, and then converge on rev2.
func TestWorkerDropsStaleRenderAndRequeues(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, mermaidBody("v1", 1))

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	f.mm.fn = func(ctx context.Context, srcs []string) ([]string, error) {
		once.Do(func() {
			close(entered)
			<-release
		})
		out := make([]string, len(srcs))
		for i := range srcs {
			out[i] = "<svg data-ok=\"1\"></svg>"
		}
		return out, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.w.Run(ctx)
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never started rendering")
	}
	// Save while the job for revision 1 is blocked inside the renderer.
	f.save(workerTestNote, 2, mermaidBody("v2", 1))
	close(release)

	waitFor(t, "ready at revision 2", func() bool {
		r := f.renderState(workerTestNote)
		return r.status == "ready" && r.rendered.Valid && r.rendered.Int64 == 2
	})
	body, err := f.index(workerTestNote)
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	if !strings.Contains(string(body), "v2") {
		t.Fatal("index.html does not contain the rev2 body")
	}
	if strings.Contains(string(body), "v1") {
		t.Fatal("index.html contains the stale rev1 body")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop after context cancellation")
	}
}

// TestWorkerStaleCheckSkipsArtifactWrite proves the pre-write revision check:
// revision 2 lands while revision 1 is rendering, so the worker must not write
// anything and must leave the row queued for the newer content.
func TestWorkerStaleCheckSkipsArtifactWrite(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, mermaidBody("v1", 1))
	f.mm.fn = func(ctx context.Context, srcs []string) ([]string, error) {
		f.save(workerTestNote, 2, "v2")
		return []string{"<svg></svg>"}, nil
	}

	found, err := f.w.processNext(context.Background())
	if err != nil || !found {
		t.Fatalf("processNext = %v, %v; want one job", found, err)
	}
	r := f.renderState(workerTestNote)
	if r.status != "queued" {
		t.Fatalf("status = %q, want queued", r.status)
	}
	if r.rendered.Valid {
		t.Fatalf("rendered_revision = %d, want NULL", r.rendered.Int64)
	}
	if _, err := f.index(workerTestNote); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale render wrote index.html (err = %v)", err)
	}
}

// TestWorkerCASRefusesStaleWriteBack exercises the conditional DB update
// directly: the artifact for job revision 1 may not be recorded once the row
// has moved to revision 2.
func TestWorkerCASRefusesStaleWriteBack(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, "v1")
	job, err := f.db.ClaimNextRender(context.Background(), time.Now().UTC())
	if err != nil {
		t.Fatalf("ClaimNextRender: %v", err)
	}
	f.save(workerTestNote, 2, "v2") // content moved on while the job was running

	ok, err := f.db.MarkRenderReady(context.Background(), job)
	if err != nil {
		t.Fatalf("MarkRenderReady: %v", err)
	}
	if ok {
		t.Fatal("CAS accepted a write-back for a stale revision")
	}
	r := f.renderState(workerTestNote)
	if r.rendered.Valid {
		t.Fatalf("rendered_revision = %d, want NULL", r.rendered.Int64)
	}
	// Saving revision 2 also moves the row back to queued: the render result for
	// revision 1 is stale by definition, so the worker must not treat it as
	// publishing anything. (MarkRenderQueued below is then a no-op, kept to prove
	// the caller's requeue path stays harmless.)
	if r.status != "queued" {
		t.Fatalf("status = %q, want queued after a newer save", r.status)
	}

	if err := f.db.MarkRenderQueued(context.Background(), workerTestNote); err != nil {
		t.Fatalf("MarkRenderQueued: %v", err)
	}
	if got := f.renderState(workerTestNote).status; got != "queued" {
		t.Fatalf("status after requeue = %q, want queued", got)
	}
}

// TestWorkerDoesNotRecreateDeletedNoteDir covers a delete that lands between
// the pre-write re-read and the write. The worker does not hold the HTTP layer's
// per-note lock, and note.WriteFileAtomic creates its parent directory, so an
// unguarded write would resurrect data/notes/<user>/<id> with a stray
// index.html and a restore would then conflict forever. The worker must requeue
// and leave the filesystem alone instead.
func TestWorkerDoesNotRecreateDeletedNoteDir(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, "v1")
	dir := filepath.Dir(f.notePath(workerTestNote))
	f.w.testHookAfterReread = func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("simulate delete: %v", err)
		}
	}

	if found, err := f.w.processNext(context.Background()); err != nil || !found {
		t.Fatalf("processNext = %v, %v; want the job", found, err)
	}
	if r := f.renderState(workerTestNote); r.status != "queued" || r.rendered.Valid {
		t.Fatalf("render row = %+v, want queued with no artifact", r)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worker recreated the deleted note directory: %v", err)
	}
}

// TestWorkerSingleMermaidFailureKeepsPageReady: "" in one slot degrades only
// that diagram; the page and the other diagram are still produced.
func TestWorkerSingleMermaidFailureKeepsPageReady(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, mermaidBody("body", 2))
	f.mm.fn = func(ctx context.Context, srcs []string) ([]string, error) {
		return []string{"<svg data-ok=\"yes\"></svg>", ""}, nil
	}

	if found, err := f.w.processNext(context.Background()); err != nil || !found {
		t.Fatalf("processNext = %v, %v", found, err)
	}
	r := f.renderState(workerTestNote)
	if r.status != "ready" {
		t.Fatalf("status = %q, want ready (err %q)", r.status, r.errText.String)
	}
	if !r.rendered.Valid || r.rendered.Int64 != 1 {
		t.Fatalf("rendered_revision = %+v, want 1", r.rendered)
	}
	body, err := f.index(workerTestNote)
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	html := string(body)
	if !strings.Contains(html, "<svg") {
		t.Fatal("the successful diagram is missing")
	}
	if !strings.Contains(html, "mermaid-error") || !strings.Contains(html, "data-i=\"1\"") {
		t.Fatalf("failed diagram did not degrade to a mermaid-error placeholder:\n%s", html)
	}
	if !strings.Contains(html, "class=\"mermaid-src\"") {
		t.Fatal("failed diagram did not keep its source")
	}
}

// TestWorkerWholePageFailureKeepsOldArtifact: a dead browser session must not
// touch the previous artifact, and must record failed + a bounded error.
func TestWorkerWholePageFailureKeepsOldArtifact(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, mermaidBody("v1", 1))
	old := []byte("old artifact bytes")
	dir, err := note.NoteDir(f.dataDir, workerTestUser, workerTestNote)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), old, 0o600); err != nil {
		t.Fatal(err)
	}
	f.mm.fn = func(ctx context.Context, srcs []string) ([]string, error) {
		return nil, errors.New("browser session died")
	}

	if found, err := f.w.processNext(context.Background()); err != nil || !found {
		t.Fatalf("processNext = %v, %v", found, err)
	}
	r := f.renderState(workerTestNote)
	if r.status != "failed" {
		t.Fatalf("status = %q, want failed", r.status)
	}
	if !strings.Contains(r.errText.String, "browser session died") {
		t.Fatalf("render_error = %q", r.errText.String)
	}
	if r.rendered.Valid {
		t.Fatalf("rendered_revision = %d, want NULL (failure must not advance it)", r.rendered.Int64)
	}
	if r.started.Valid {
		t.Fatalf("render_started_at = %v, want NULL", r.started.Time)
	}
	got, err := f.index(workerTestNote)
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	if string(got) != string(old) {
		t.Fatalf("failure replaced the old artifact: %q", got)
	}

	// Manual requeue is the only way out of failed.
	if err := f.db.EnqueueRender(context.Background(), workerTestNote); err != nil {
		t.Fatalf("EnqueueRender: %v", err)
	}
	r = f.renderState(workerTestNote)
	if r.status != "queued" || r.errText.Valid {
		t.Fatalf("after requeue: status %q, error %+v", r.status, r.errText)
	}
}

// TestWorkerSkipsRendererWithoutMermaid: a note without diagrams must never
// launch Chromium.
func TestWorkerSkipsRendererWithoutMermaid(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, "just text, no diagrams")
	f.mm.fn = func(ctx context.Context, srcs []string) ([]string, error) {
		panic("RenderAll called for a note without mermaid")
	}

	if found, err := f.w.processNext(context.Background()); err != nil || !found {
		t.Fatalf("processNext = %v, %v", found, err)
	}
	if got := f.mm.callCount(); got != 0 {
		t.Fatalf("RenderAll calls = %d, want 0", got)
	}
	r := f.renderState(workerTestNote)
	if r.status != "ready" {
		t.Fatalf("status = %q, want ready", r.status)
	}
}

// TestWorkerBatchesMermaidSources: RenderAll has a 10s ceiling, so 21 diagrams
// must be small calls (8, 8, 5), concatenated in order. Eight diagrams is the
// largest chunk that keeps a slow-but-valid note inside the ceiling.
func TestWorkerBatchesMermaidSources(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, mermaidBody("many", 21))
	f.mm.fn = func(ctx context.Context, srcs []string) ([]string, error) {
		out := make([]string, len(srcs))
		for i := range srcs {
			out[i] = fmt.Sprintf("<svg data-batch=\"%d\"></svg>", len(srcs))
		}
		return out, nil
	}

	if found, err := f.w.processNext(context.Background()); err != nil || !found {
		t.Fatalf("processNext = %v, %v", found, err)
	}
	if got, want := fmt.Sprint(f.mm.batchLens()), "[8 8 5]"; got != want {
		t.Fatalf("batch sizes = %s, want %s", got, want)
	}
	r := f.renderState(workerTestNote)
	if r.status != "ready" || !r.rendered.Valid || r.rendered.Int64 != 1 {
		t.Fatalf("render row = %+v, want ready at 1", r)
	}
	body, err := f.index(workerTestNote)
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	html := string(body)
	if strings.Contains(html, "class=\"mermaid\"") {
		t.Fatal("an unfilled mermaid placeholder remains")
	}
	if got := strings.Count(html, "<svg"); got != 21 {
		t.Fatalf("svg count = %d, want 21", got)
	}
}

// TestWorkerRendersReadyRowWithNewerRevision covers the second half of the
// pending predicate: content saved after a render finished leaves the row
// ready with rendered_revision behind revision, and the worker must pick it up
// even though the status is not queued.
func TestWorkerRendersReadyRowWithNewerRevision(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, "v1")
	if found, err := f.w.processNext(context.Background()); err != nil || !found {
		t.Fatalf("first processNext = %v, %v", found, err)
	}
	if r := f.renderState(workerTestNote); r.status != "ready" || !r.rendered.Valid || r.rendered.Int64 != 1 {
		t.Fatalf("after rev1: %+v, want ready at 1", r)
	}

	f.save(workerTestNote, 2, "v2")
	if r := f.renderState(workerTestNote); r.status != "queued" || r.rendered.Int64 != 1 || r.revision != 2 {
		t.Fatalf("after rev2 save: %+v, want queued rendered=1 revision=2", r)
	}
	// A row can also be ready-and-stale (a save that predates the requeue-on-save
	// rule, or a restored index). The pending predicate must still pick it up.
	if _, err := f.db.Exec(context.Background(),
		"UPDATE notes SET render_status = 'ready' WHERE id = $1", workerTestNote); err != nil {
		t.Fatalf("flip row to ready: %v", err)
	}
	if r := f.renderState(workerTestNote); r.status != "ready" || r.rendered.Int64 != 1 || r.revision != 2 {
		t.Fatalf("after flip: %+v, want ready rendered=1 revision=2", r)
	}

	if found, err := f.w.processNext(context.Background()); err != nil || !found {
		t.Fatalf("second processNext = %v, %v; want the stale-ready row", found, err)
	}
	if r := f.renderState(workerTestNote); r.status != "ready" || !r.rendered.Valid || r.rendered.Int64 != 2 {
		t.Fatalf("after rev2 render: %+v, want ready at 2", r)
	}
	body, err := f.index(workerTestNote)
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	if !strings.Contains(string(body), "v2") {
		t.Fatal("index.html still shows rev1")
	}
}

// TestWorkerFailureOnStaleRevisionRequeues: a whole-page failure discovered
// after the content moved on belongs to a revision that no longer exists, so
// the row is requeued rather than marked failed.
func TestWorkerFailureOnStaleRevisionRequeues(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, mermaidBody("v1", 1))
	f.mm.fn = func(ctx context.Context, srcs []string) ([]string, error) {
		f.save(workerTestNote, 2, mermaidBody("v2", 1))
		return nil, errors.New("browser session died")
	}

	if found, err := f.w.processNext(context.Background()); err != nil || !found {
		t.Fatalf("processNext = %v, %v", found, err)
	}
	r := f.renderState(workerTestNote)
	if r.status != "queued" {
		t.Fatalf("status = %q, want queued for the newer revision", r.status)
	}
	if r.errText.Valid {
		t.Fatalf("render_error = %q, want NULL", r.errText.String)
	}
}

// TestRunResetsRenderingOnStartup: a row left in rendering by a killed process
// must be picked up by a fresh Run.
func TestRunResetsRenderingOnStartup(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, "hello")
	if _, err := f.db.Exec(context.Background(),
		"UPDATE notes SET render_status = 'rendering', render_started_at = $1 WHERE id = $2",
		time.Now().UTC(), workerTestNote); err != nil {
		t.Fatal(err)
	}
	f.mm.fn = func(ctx context.Context, srcs []string) ([]string, error) {
		t.Fatal("RenderAll called for a note without mermaid")
		return nil, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.w.Run(ctx)
	}()
	waitFor(t, "startup reset to ready", func() bool {
		return f.renderState(workerTestNote).status == "ready"
	})
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

// TestWorkerSyncsDriftedRevisionFromFile is the Critical: note.md is at revision
// 3 while the index row still says 1 (indexNote is best-effort). The file is the
// truth: the worker adopts its revision, updated_at and title, requeues once and
// then renders revision 3 instead of looping on revision 1 forever.
func TestWorkerSyncsDriftedRevisionFromFile(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, mermaidBody("v1", 1))
	f.rewriteFile(workerTestNote, 3, mermaidBody("v3", 1))

	found, err := f.w.processNext(context.Background())
	if err != nil || !found {
		t.Fatalf("processNext (drifted) = %v, %v; want the rev1 job", found, err)
	}

	rev, title, updatedAt := f.noteMeta(workerTestNote)
	if rev != 3 {
		t.Fatalf("revision after sync = %d, want 3", rev)
	}
	if title != "标题 3" {
		t.Fatalf("title after sync = %q, want %q", title, "标题 3")
	}
	if updatedAt != "2026-12-14T10:00:03Z" {
		t.Fatalf("updated_at after sync = %q, want the file's 2026-12-14T10:00:03Z", updatedAt)
	}
	if r := f.renderState(workerTestNote); r.status != "queued" || r.rendered.Valid {
		t.Fatalf("after sync: %+v, want queued with no new artifact", r)
	}

	found, err = f.w.processNext(context.Background())
	if err != nil || !found {
		t.Fatalf("processNext (resynced) = %v, %v; want the rev3 job", found, err)
	}
	r := f.renderState(workerTestNote)
	if r.revision != 3 || r.status != "ready" || !r.rendered.Valid || r.rendered.Int64 != 3 {
		t.Fatalf("row after render = %+v, want ready at 3", r)
	}
	body, err := f.index(workerTestNote)
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	if !strings.Contains(string(body), "v3") || strings.Contains(string(body), "v1") {
		t.Fatal("index.html does not contain exactly the rev3 body")
	}
}

// TestWorkerDriftedRevisionDoesNotStarveQueue keeps the whole Critical honest:
// at the same updated_at the drifted note sorts first, so the old behaviour
// starved every other note behind it. Both notes must reach ready.
func TestWorkerDriftedRevisionDoesNotStarveQueue(t *testing.T) {
	const other = "01J2K3M4N5P6Q7R8S9T0V1W2X4"
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, mermaidBody("drifted-v1", 1))
	f.save(other, 1, mermaidBody("other-v1", 1))
	f.rewriteFile(workerTestNote, 3, mermaidBody("drifted-v3", 1))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.w.Run(ctx)
	}()

	waitFor(t, "drifted note ready at revision 3", func() bool {
		r := f.renderState(workerTestNote)
		return r.status == "ready" && r.rendered.Valid && r.rendered.Int64 == 3
	})
	waitFor(t, "queued note behind the drifted one ready at revision 1", func() bool {
		r := f.renderState(other)
		return r.status == "ready" && r.rendered.Valid && r.rendered.Int64 == 1
	})

	body, err := f.index(other)
	if err != nil {
		t.Fatalf("read index.html of the queued note: %v", err)
	}
	if !strings.Contains(string(body), "other-v1") {
		t.Fatal("the unrelated note was rendered with the wrong body")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

// TestWorkerFailsAfterRepeatedRevisionSyncFailures proves the bounded retries:
// a store that can never apply the sync must end in failed with the reindex
// hint after five attempts, and each requeue must pause instead of spinning.
func TestWorkerFailsAfterRepeatedRevisionSyncFailures(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, "v1")
	f.rewriteFile(workerTestNote, 3, "v3")
	for _, stmt := range []string{
		"CREATE OR REPLACE FUNCTION refuse_revision_sync() RETURNS trigger LANGUAGE plpgsql AS $$ " +
			"BEGIN RAISE EXCEPTION 'sync blocked'; END $$",
		"CREATE TRIGGER refuse_revision_sync BEFORE UPDATE OF revision ON notes " +
			"FOR EACH ROW EXECUTE FUNCTION refuse_revision_sync()",
	} {
		if _, err := f.db.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("create trigger: %v", err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(done)
		f.w.Run(ctx)
	}()
	waitFor(t, "row failed after the retry budget", func() bool {
		return f.renderState(workerTestNote).status == "failed"
	})
	elapsed := time.Since(start)

	r := f.renderState(workerTestNote)
	if r.errText.String != revisionOutOfSyncMessage {
		t.Fatalf("render_error = %q, want %q", r.errText.String, revisionOutOfSyncMessage)
	}
	if r.rendered.Valid {
		t.Fatalf("rendered_revision = %d, want NULL", r.rendered.Int64)
	}
	if got := f.w.sleeps.Load(); got < maxRevisionSyncAttempts-1 {
		t.Fatalf("sleeps = %d, want at least %d (one per requeue)", got, maxRevisionSyncAttempts-1)
	}
	if min := time.Duration(maxRevisionSyncAttempts-1) * f.w.pollInterval; elapsed < min {
		t.Fatalf("five failed attempts took %v, want at least %v; the loop is spinning", elapsed, min)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

// TestWorkerSaveBetweenRereadAndRenameRequeues closes the window the pre-write
// re-read cannot see: a save lands after that check but before the rename. The
// page written for revision 1 must never be recorded as ready; the row must
// requeue and converge on revision 2.
func TestWorkerSaveBetweenRereadAndRenameRequeues(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, mermaidBody("v1", 1))
	var once sync.Once
	f.w.testHookAfterReread = func() {
		once.Do(func() {
			f.save(workerTestNote, 2, mermaidBody("v2", 1))
		})
	}

	if found, err := f.w.processNext(context.Background()); err != nil || !found {
		t.Fatalf("processNext (late save) = %v, %v", found, err)
	}
	r := f.renderState(workerTestNote)
	if r.revision != 2 || r.status != "queued" || r.rendered.Valid {
		t.Fatalf("after the late save: %+v, want queued at revision 2 with no ready artifact", r)
	}

	if found, err := f.w.processNext(context.Background()); err != nil || !found {
		t.Fatalf("processNext (rev2) = %v, %v", found, err)
	}
	r = f.renderState(workerTestNote)
	if r.status != "ready" || !r.rendered.Valid || r.rendered.Int64 != 2 {
		t.Fatalf("row after rev2 render = %+v, want ready at 2", r)
	}
	body, err := f.index(workerTestNote)
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	if !strings.Contains(string(body), "v2") || strings.Contains(string(body), "v1") {
		t.Fatal("index.html does not contain exactly the rev2 body")
	}
}

// TestWorkerRenderErrorStripsAbsolutePaths: render_error is shown to the owner,
// so it keeps the reason but never the data directory or a filesystem path.
func TestWorkerRenderErrorStripsAbsolutePaths(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, "body")
	if err := os.Remove(f.notePath(workerTestNote)); err != nil {
		t.Fatalf("remove note.md: %v", err)
	}

	if found, err := f.w.processNext(context.Background()); err != nil || !found {
		t.Fatalf("processNext = %v, %v", found, err)
	}
	r := f.renderState(workerTestNote)
	if r.status != "failed" {
		t.Fatalf("status = %q, want failed (err %q)", r.status, r.errText.String)
	}
	msg := r.errText.String
	if !strings.Contains(msg, "read note.md") {
		t.Fatalf("render_error = %q, want the read reason kept", msg)
	}
	if strings.Contains(msg, f.dataDir) {
		t.Fatalf("render_error leaks the data dir: %q", msg)
	}
	if strings.Contains(msg, "/") {
		t.Fatalf("render_error leaks an absolute path: %q", msg)
	}
	if r.rendered.Valid {
		t.Fatalf("rendered_revision = %d, want NULL", r.rendered.Int64)
	}
}

// TestWorkerShortMermaidResultDegradesMissingSlots: a renderer that returns
// fewer SVG strings than sources must not fail the page; the missing indices
// degrade to the source placeholder like a per-diagram failure.
func TestWorkerShortMermaidResultDegradesMissingSlots(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, mermaidBody("many", 10))
	f.mm.fn = func(ctx context.Context, srcs []string) ([]string, error) {
		n := 3
		if len(srcs) < n {
			n = len(srcs)
		}
		out := make([]string, n)
		for i := range out {
			out[i] = "<svg data-ok=\"1\"></svg>"
		}
		return out, nil
	}

	if found, err := f.w.processNext(context.Background()); err != nil || !found {
		t.Fatalf("processNext = %v, %v", found, err)
	}
	r := f.renderState(workerTestNote)
	if r.status != "ready" || !r.rendered.Valid || r.rendered.Int64 != 1 {
		t.Fatalf("row = %+v, want ready at 1", r)
	}
	body, err := f.index(workerTestNote)
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	html := string(body)
	if strings.Contains(html, "class=\"mermaid\"") {
		t.Fatal("an unfilled mermaid placeholder remains")
	}
	if got := strings.Count(html, "<svg"); got != 5 {
		t.Fatalf("svg count = %d, want 5 (3 + 2 returned by the renderer)", got)
	}
	if got := strings.Count(html, "mermaid-error"); got != 5 {
		t.Fatalf("mermaid-error count = %d, want 5 degraded slots", got)
	}
}

// TestWorkerRetriesMarkRenderReadyOnce: if the write-back CAS itself errors the
// row would stay rendering until a restart, so the worker retries once inline.
func TestWorkerRetriesMarkRenderReadyOnce(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, "hello")
	for _, stmt := range []string{
		"CREATE SEQUENCE ready_probe_seq",
		"CREATE OR REPLACE FUNCTION fail_first_ready() RETURNS trigger LANGUAGE plpgsql AS $$ " +
			"BEGIN IF nextval('ready_probe_seq') = 1 THEN RAISE EXCEPTION 'injected ready failure'; END IF; RETURN NEW; END $$",
		"CREATE TRIGGER fail_first_ready BEFORE UPDATE OF rendered_revision ON notes " +
			"FOR EACH ROW EXECUTE FUNCTION fail_first_ready()",
	} {
		if _, err := f.db.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("prepare retry probe (%s): %v", stmt, err)
		}
	}

	if found, err := f.w.processNext(context.Background()); err != nil || !found {
		t.Fatalf("processNext = %v, %v", found, err)
	}
	r := f.renderState(workerTestNote)
	if r.status != "ready" || !r.rendered.Valid || r.rendered.Int64 != 1 {
		t.Fatalf("row = %+v, want ready at 1 after the inline retry", r)
	}
	var probe int64
	if err := f.db.QueryRowContext(context.Background(), "SELECT last_value FROM ready_probe_seq").Scan(&probe); err != nil {
		t.Fatalf("read probe: %v", err)
	}
	if probe != 2 {
		t.Fatalf("probe = %d, want 2 (one injected failure and one successful write-back)", probe)
	}
	if _, err := f.index(workerTestNote); err != nil {
		t.Fatalf("artifact missing after retried write-back: %v", err)
	}
}

// TestRunReadySignalsAfterResettingRendering is review item 8: serve must not
// answer its first request until the startup reset has been applied, otherwise
// a request can observe rows left in "rendering" by the previous process. The
// row below is deleted so the claim loop cannot touch it again: whenever the
// ready channel closes, the status must already be queued with the stale
// timestamps cleared.
func TestRunReadySignalsAfterResettingRendering(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, "hello")
	when, err := time.Parse(time.RFC3339, "2026-12-14T10:00:01Z")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(context.Background(),
		"UPDATE notes SET render_status = 'rendering', render_started_at = $1, render_error = 'stale', "+
			"rendered_revision = NULL, deleted_at = $2 WHERE id = $3", when, when, workerTestNote); err != nil {
		t.Fatalf("prepare interrupted render: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.w.RunReady(ctx, ready)
	}()

	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("RunReady never signalled readiness")
	}
	r := f.renderState(workerTestNote)
	if r.status != "queued" {
		t.Fatalf("status when ready closed = %q, want queued: the reset ran after readiness", r.status)
	}
	if r.started.Valid {
		t.Fatalf("render_started_at when ready closed = %v, want NULL", r.started.Time)
	}
	if r.errText.Valid {
		t.Fatalf("render_error when ready closed = %q, want NULL", r.errText.String)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunReady did not stop after cancellation")
	}
}

// TestRunReadyWithoutDatabaseStillSignals: a worker built without a store must
// not deadlock a server that waits on readiness.
func TestRunReadyWithoutDatabaseStillSignals(t *testing.T) {
	w := NewWorker(nil, nil, t.TempDir())
	ready := make(chan struct{})
	w.RunReady(context.Background(), ready)
	select {
	case <-ready:
	default:
		t.Fatal("RunReady returned without signalling readiness")
	}
}

// TestRunClosesNoReadyChannel is the nil-channel guard: Run passes nil and the
// signal helper must be a no-op rather than a nil-channel close.
func TestRunClosesNoReadyChannel(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, "hello")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.w.Run(ctx) // must not panic on the nil ready channel
	}()
	waitFor(t, "the note to render", func() bool {
		r := f.renderState(workerTestNote)
		return r.status == "ready" && r.rendered.Valid && r.rendered.Int64 == 1
	})
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

// TestWorkerMarksArtifact: the worker's atomically published page carries the
// current-note marker and can be verified through the same handle that will be
// streamed for collections.
func TestWorkerMarksArtifact(t *testing.T) {
	f := newWorkerEnv(t)
	f.save(workerTestNote, 1, "hello **artifact**")
	found, err := f.w.processNext(context.Background())
	if err != nil || !found {
		t.Fatalf("processNext = %v, %v; want one rendered job", found, err)
	}

	doc, err := note.Read(f.notePath(workerTestNote))
	if err != nil {
		t.Fatalf("read note.md: %v", err)
	}
	handle, err := OpenCurrentArtifact(f.indexPath(workerTestNote), doc)
	if err != nil {
		t.Fatalf("worker artifact is not verifiable: %v", err)
	}
	body, err := io.ReadAll(handle)
	handle.Close()
	if err != nil {
		t.Fatalf("read worker artifact: %v", err)
	}
	raw, err := f.index(workerTestNote)
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	if !bytes.Equal(body, raw) {
		t.Fatal("verified handle content differs from the atomically published index.html")
	}
	if !bytes.Contains(body, []byte("<strong>artifact</strong>")) {
		t.Fatalf("rendered artifact does not contain the note body:\n%s", body)
	}

	// A title change must reject the artifact the worker just wrote.
	stale := doc
	stale.Front.Title += " changed"
	if h, err := OpenCurrentArtifact(f.indexPath(workerTestNote), stale); err == nil {
		h.Close()
		t.Fatal("worker artifact verified for a different title")
	}
}
