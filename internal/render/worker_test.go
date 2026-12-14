package render

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"notebook/internal/note"
	"notebook/internal/store"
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
	db, err := store.Open(filepath.Join(dir, "notebook.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close db: %v", err)
		}
	})
	if err := db.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	mm := &fakeMermaid{}
	w := NewWorker(db, mm, dir)
	w.pollInterval = 5 * time.Millisecond
	return &workerEnv{t: t, dataDir: dir, db: db, mm: mm, w: w}
}

// save writes note.md and indexes it, exactly like the HTTP layer: content
// columns only, render columns untouched.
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
	started  sql.NullString
}

func (f *workerEnv) renderState(id string) renderRow {
	f.t.Helper()
	var r renderRow
	err := f.db.QueryRowContext(context.Background(),
		"SELECT revision, render_status, rendered_revision, render_error, render_started_at FROM notes WHERE id = ?", id).
		Scan(&r.revision, &r.status, &r.rendered, &r.errText, &r.started)
	if err != nil {
		f.t.Fatalf("read render row %s: %v", id, err)
	}
	return r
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
	if r.status != "rendering" {
		t.Fatalf("status = %q, want rendering until the caller requeues", r.status)
	}

	if err := f.db.MarkRenderQueued(context.Background(), workerTestNote); err != nil {
		t.Fatalf("MarkRenderQueued: %v", err)
	}
	if got := f.renderState(workerTestNote).status; got != "queued" {
		t.Fatalf("status after requeue = %q, want queued", got)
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
		t.Fatalf("render_started_at = %q, want NULL", r.started.String)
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
// must be two calls (20 then 1), concatenated in order.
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
	if got, want := fmt.Sprint(f.mm.batchLens()), "[20 1]"; got != want {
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
	if r := f.renderState(workerTestNote); r.status != "ready" || r.rendered.Int64 != 1 || r.revision != 2 {
		t.Fatalf("after rev2 save: %+v, want ready rendered=1 revision=2", r)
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
		"UPDATE notes SET render_status = 'rendering', render_started_at = ? WHERE id = ?",
		time.Now().UTC().Format(time.RFC3339), workerTestNote); err != nil {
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
