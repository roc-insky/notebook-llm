package render

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"notebook/internal/note"
	"notebook/internal/store"
)

// Job is one render request. It is only a wakeup hint: the worker always claims
// work from the database, so a dropped Enqueue loses no work.
type Job struct {
	NoteID   string
	UserID   string
	Revision int
}

// Queue is what the HTTP layer needs from the worker: a non-blocking wakeup for
// new work and a manual retry for a failed render.
type Queue interface {
	Enqueue(Job)
	Retry(noteID string) error
}

var _ Queue = (*Worker)(nil)

const (
	// defaultPollInterval is how long Run waits before polling the database
	// again when no wakeup arrives. Short enough that a render starts promptly,
	// long enough that an idle worker is cheap.
	defaultPollInterval = 200 * time.Millisecond

	// mermaidBatchSize bounds each MermaidRenderer.RenderAll call. RenderAll has
	// a 10s ceiling for the whole call, so a note with many diagrams is rendered
	// in small chunks: eight slow-but-valid diagrams fit that ceiling, and one
	// chunk timing out would otherwise fail the whole page.
	mermaidBatchSize = 8

	// maxRevisionSyncAttempts bounds how many consecutive times one note may be
	// requeued for a revision mismatch. A mismatch the index can never be
	// repaired from (a broken store, a corrupt front matter revision) must
	// surface as failed instead of looping forever.
	maxRevisionSyncAttempts = 5

	// revisionOutOfSyncMessage is the render_error shown when the retry budget
	// above is exhausted; it names the only repair path.
	revisionOutOfSyncMessage = "revision out of sync; stop the service and run notebook reindex"

	// maxRenderErrorBytes bounds render_error. It is shown to the owner, so it
	// must stay useful but never become a log dump.
	maxRenderErrorBytes = 500
)

// Worker renders queued notes one at a time. The database is the queue; the
// in-memory channel only wakes Run early, which is why Enqueue may drop a
// wakeup without losing work.
//
// One goroutine is deliberate: there is a single process and a single SQLite
// connection, so parallelism would only serialise in the database driver while
// complicating the claim/write-back protocol.
type Worker struct {
	db      *store.DB
	mm      MermaidRenderer
	dataDir string
	wake    chan struct{}
	// pollInterval is a field so tests can shorten it.
	pollInterval time.Duration

	// attemptsMu guards attempts, the in-memory count of consecutive revision
	// mismatches per note. It is deliberately not persisted: a restart resets
	// the render columns anyway, so the note gets a fresh budget with them.
	attemptsMu sync.Mutex
	attempts   map[string]int

	// sleeps counts poll waits. Tests assert it to prove that no requeue or
	// error path turns Run into a busy loop.
	sleeps atomic.Int64

	// testHookAfterReread runs between the pre-write revision check and the
	// artifact rename. Tests use it to land a save inside that window;
	// production never sets it.
	testHookAfterReread func()

	// imageClient performs remote image downloads. nil means the hardened
	// default (public addresses only); tests inject an httptest client.
	imageClient *http.Client
}

// NewWorker builds a render worker for the note tree under dataDir (the same
// cfg.DataDir the HTTP layer writes note.md into). mm may be nil only if no
// note has diagrams; a note that needs Mermaid fails cleanly instead of
// panicking.
func NewWorker(db *store.DB, mm MermaidRenderer, dataDir string) *Worker {
	return &Worker{
		db:           db,
		mm:           mm,
		dataDir:      dataDir,
		wake:         make(chan struct{}, 1),
		pollInterval: defaultPollInterval,
		attempts:     make(map[string]int),
	}
}

// Enqueue wakes the worker. It never blocks: if the buffer is full a wakeup is
// already pending, and if the send races with a running loop the DB poll in Run
// still finds the job.
func (w *Worker) Enqueue(Job) {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Retry requeues a failed note and wakes the worker. It is the manual path
// behind POST /api/notes/{id}/render; EnqueueRender is a no-op for a note that
// is not failed.
func (w *Worker) Retry(noteID string) error {
	if err := w.db.EnqueueRender(context.Background(), noteID); err != nil {
		return err
	}
	w.Enqueue(Job{NoteID: noteID})
	return nil
}

// Run renders until ctx is canceled. It first requeues rows left in rendering
// by a previous process, then loops: claim one job, render it, repeat. On an
// empty queue it waits for a wakeup, the poll interval, or cancellation.
func (w *Worker) Run(ctx context.Context) { w.RunReady(ctx, nil) }

// RunReady is Run and additionally closes ready once the startup reset has
// run: at that point the worker owns the queue and no row is still marked
// "rendering" by a previous process. Serve waits for that signal before
// ListenAndServe so the first request can never see a row that is about to be
// requeued underneath it.
//
// ready is closed exactly once and always before the loop starts, including on
// the no-database path and on cancellation during the reset; a nil channel is
// the plain Run behaviour.
func (w *Worker) RunReady(ctx context.Context, ready chan<- struct{}) {
	signalReady := func() {
		if ready != nil {
			close(ready)
			ready = nil
		}
	}
	if w.db == nil {
		slog.Error("render worker: no database")
		signalReady()
		return
	}
	if n, err := w.db.ResetRendering(ctx); err != nil {
		if ctx.Err() != nil {
			signalReady()
			return
		}
		// Listening without a clean reset is better than never listening; the
		// failed rows stay queued and the next claim pass will not pick them
		// up until a restart or an explicit render request, which is logged.
		slog.Error("render worker: reset rendering", "error", err)
	} else if n > 0 {
		slog.Info("render worker: requeued interrupted renders", "notes", n)
	}
	signalReady()

	for {
		if ctx.Err() != nil {
			return
		}
		found, err := w.processNext(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Error("render worker", "error", err)
			// A persistent store error must not turn Run into a busy loop;
			// the next poll retries.
			w.wait(ctx)
			continue
		}
		if found {
			continue
		}
		w.wait(ctx)
	}
}

// processNext claims and renders at most one note. found reports whether a job
// was claimed; an empty queue is (false, nil), not an error.
func (w *Worker) processNext(ctx context.Context) (found bool, err error) {
	job, err := w.db.ClaimNextRender(ctx, time.Now().UTC())
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := w.render(ctx, job); err != nil {
		return true, err
	}
	return true, nil
}

// wait blocks until there is a reason to poll again. Every path that leaves
// work queued but made no progress (a requeue, an error, an empty poll) goes
// through here, so Run can never spin on a single row.
func (w *Worker) wait(ctx context.Context) {
	d := w.pollInterval
	if d <= 0 {
		d = defaultPollInterval
	}
	w.sleeps.Add(1)
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-w.wake:
	case <-t.C:
	}
}

// render turns one note.md into index.html. Whole-page failures are recorded on
// the row and leave the previous artifact in place; a stale pre-write check or
// a stale CAS requeues instead of publishing the result.
func (w *Worker) render(ctx context.Context, job store.RenderJob) error {
	dir, err := note.NoteDir(w.dataDir, job.UserID, job.NoteID)
	if err != nil {
		return w.fail(ctx, job, fmt.Errorf("note path: %w", err))
	}
	notePath := filepath.Join(dir, "note.md")

	doc, err := note.Read(notePath)
	if err != nil {
		return w.fail(ctx, job, fmt.Errorf("read note.md: %w", err))
	}
	if doc.Front.ID != job.NoteID || doc.Front.Owner != job.UserID {
		return w.fail(ctx, job, fmt.Errorf("note.md identity mismatch: id %q owner %q", doc.Front.ID, doc.Front.Owner))
	}

	// The file is the truth. indexNote is best-effort, so note.md can legitimately
	// be ahead of the index row. Without this branch the job would requeue at the
	// stale revision forever and, because updated_at never moved, the row would
	// stay first in ORDER BY updated_at and starve every other note.
	if doc.Front.Revision != job.Revision {
		return w.syncRevisionFromFile(ctx, job, doc.Front)
	}

	// A note deleted while it sat in the queue must not download anything: the
	// assets would be written into a directory the trash move is about to take
	// (or just took), and cleaning that up is the worker's job below. Checking
	// here keeps the common case cheap.
	if _, err := os.Stat(notePath); err != nil {
		return w.requeue(ctx, job)
	}
	assetsDir := filepath.Join(dir, "assets")
	images := NewImageFetcher(assetsDir)
	images.Client = w.imageClient
	body, mermaidSrcs, err := MarkdownWithImages(ctx, []byte(doc.Body), images)
	if err != nil {
		return w.fail(ctx, job, fmt.Errorf("markdown: %w", err))
	}
	for _, failure := range images.Failures() {
		// Bounded by the fetcher's per-note cap; the page keeps the remote URL.
		slog.Warn("render worker: remote image left remote", "note", job.NoteID, "detail", failure)
	}

	svgs, err := w.renderDiagrams(ctx, mermaidSrcs)
	if err != nil {
		if ctx.Err() != nil {
			return w.requeue(ctx, job)
		}
		return w.fail(ctx, job, err)
	}

	page := MarkArtifact(Page(injectMermaid(body, mermaidSrcs, svgs), CSS(), doc.Front.Title), doc)

	// CAS before writing: if note.md changed while rendering, the page is for
	// content that no longer exists, so do not touch the artifact at all.
	current, err := note.Read(notePath)
	if err != nil {
		return w.fail(ctx, job, fmt.Errorf("re-read note.md: %w", err))
	}
	if current.Front.Revision != job.Revision {
		return w.requeue(ctx, job)
	}
	if hook := w.testHookAfterReread; hook != nil {
		hook()
	}

	// Deleting a note moves its directory to the trash, and the worker does not
	// hold the HTTP layer's per-note lock, so the directory can vanish between
	// the re-read above and the write below. Refuse to recreate it: an index.html
	// with no note.md would resurrect data/notes/<user>/<id>, and a later restore
	// would then dead-end on "note directory already exists".
	if _, err := os.Stat(notePath); err != nil {
		removeCreatedAssets(images.Created(), dir, assetsDir)
		return w.requeue(ctx, job)
	}
	indexPath := filepath.Join(dir, "index.html")
	if err := note.WriteFileAtomic(indexPath, page, 0o600); err != nil {
		return w.fail(ctx, job, fmt.Errorf("write index.html: %w", err))
	}
	// The same race can land after the write. Undo the artifact rather than leave
	// an orphan directory behind; os.Remove on a directory only succeeds when it
	// is empty, so a concurrent save's files are never touched.
	if _, err := os.Stat(notePath); err != nil {
		_ = os.Remove(indexPath)
		removeCreatedAssets(images.Created(), dir, assetsDir)
		return w.requeue(ctx, job)
	}

	// CAS after writing: the DB update is conditional on the row still being at
	// the rendered revision, so a save that landed between the re-read and the
	// rename can never mark a newer revision ready with this artifact.
	ok, err := w.markRenderReady(ctx, job)
	if err != nil {
		// The artifact is on disk but the row would stay rendering until the next
		// restart. Retry once inline, then report the failure instead of
		// swallowing it (restart recovery is the fallback).
		slog.Warn("render worker: mark render ready failed, retrying once", "note", job.NoteID, "revision", job.Revision, "error", err)
		ok, err = w.markRenderReady(ctx, job)
	}
	if err != nil {
		slog.Error("render worker: mark render ready", "note", job.NoteID, "revision", job.Revision, "error", err)
		return err
	}
	if !ok {
		// The CAS refused: a save landed after the pre-write check. The row is
		// still rendering at a newer revision; requeue it and let the next claim
		// build the fresh artifact.
		return w.requeue(ctx, job)
	}
	w.clearRevisionAttempts(job.NoteID)
	return nil
}

// removeCreatedAssets undoes the downloads of a render that lost the note to a
// concurrent delete. Only files this render created are removed: a cached image
// belongs to an earlier render and the trash copy may still need nothing from
// this directory. os.Remove on a directory only succeeds when it is empty, so a
// concurrent save's files are never touched.
func removeCreatedAssets(created []string, noteDir, assetsDir string) {
	for _, path := range created {
		_ = os.Remove(path)
	}
	_ = os.Remove(assetsDir)
	_ = os.Remove(noteDir)
}

// markRenderReady runs the write-back CAS on a context detached from shutdown,
// so a stopping worker still finishes recording a completed render.
func (w *Worker) markRenderReady(ctx context.Context, job store.RenderJob) (bool, error) {
	fctx, cancel := finalContext(ctx)
	defer cancel()
	return w.db.MarkRenderReady(fctx, job)
}

// renderDiagrams renders srcs in order, in batches. It returns nil without
// touching the browser when there is nothing to render, and a "" entry for each
// diagram that failed (RenderAll reports per-diagram failure that way).
func (w *Worker) renderDiagrams(ctx context.Context, srcs []string) ([]string, error) {
	if len(srcs) == 0 {
		return nil, nil
	}
	if w.mm == nil {
		return nil, fmt.Errorf("no mermaid renderer configured for %d diagram(s)", len(srcs))
	}
	out := make([]string, 0, len(srcs))
	for start := 0; start < len(srcs); start += mermaidBatchSize {
		end := start + mermaidBatchSize
		if end > len(srcs) {
			end = len(srcs)
		}
		chunk := srcs[start:end]
		svgs, err := w.mm.RenderAll(ctx, chunk)
		if err != nil {
			return nil, fmt.Errorf("mermaid: %w", err)
		}
		// A short (or long) result must degrade, not fail the page: missing
		// slots become "" and injectMermaid renders the source placeholder.
		batch := make([]string, len(chunk))
		copy(batch, svgs)
		out = append(out, batch...)
	}
	return out, nil
}

// injectMermaid replaces Markdown's placeholders with rendered SVGs. A failed
// diagram (empty svg) is degraded in place: the page still becomes ready, and
// the owner sees the diagram source plus an error marker instead of a hole.
func injectMermaid(body string, srcs, svgs []string) string {
	for i, src := range srcs {
		var replacement string
		if i < len(svgs) && svgs[i] != "" {
			replacement = svgs[i]
		} else {
			replacement = fmt.Sprintf("<div class=\"mermaid-error\" data-i=\"%d\">"+
				"<pre class=\"mermaid-src\">%s</pre></div>", i, html.EscapeString(src))
		}
		body = strings.ReplaceAll(body, fmt.Sprintf("<div class=\"mermaid\" data-i=\"%d\"></div>", i), replacement)
	}
	return body
}

// fail records a whole-page failure without touching index.html or
// rendered_revision: the last good page stays live. The error text is bounded
// so a huge decoder error cannot bloat the row.
func (w *Worker) fail(ctx context.Context, job store.RenderJob, cause error) error {
	msg := w.sanitizeError(job, cause)
	slog.Warn("render failed", "note", job.NoteID, "revision", job.Revision, "error", msg)
	fctx, cancel := finalContext(ctx)
	defer cancel()
	return w.db.MarkRenderFailed(fctx, job, msg)
}

// sanitizeError removes the worker's absolute paths from render_error. The text
// is shown on the owner's page, so it must keep the reason but not leak the data
// directory or the note's location on disk.
func (w *Worker) sanitizeError(job store.RenderJob, cause error) string {
	msg := boundError(cause)
	sep := string(filepath.Separator)
	if dir, err := note.NoteDir(w.dataDir, job.UserID, job.NoteID); err == nil {
		msg = strings.ReplaceAll(msg, dir+sep, "")
	}
	if root := strings.TrimRight(w.dataDir, sep); root != "" {
		msg = strings.ReplaceAll(msg, root+sep, "")
	}
	return msg
}

// requeue puts the claimed row back in the queue. It is used when the content
// moved on or the worker is shutting down; neither is a failure.
func (w *Worker) requeue(ctx context.Context, job store.RenderJob) error {
	fctx, cancel := finalContext(ctx)
	err := w.db.MarkRenderQueued(fctx, job.NoteID)
	cancel()
	// A requeue makes no progress by itself, so the loop must pause before it
	// tries again; otherwise one permanently stale row would spin the CPU.
	w.wait(ctx)
	return err
}

// syncRevisionFromFile repairs a row whose note.md is at a different revision.
// The file wins, but the DB write is a CAS on (old revision, rendering) so a
// concurrent save, trash or restore is never clobbered. The row is requeued
// once and the loop pauses, so the retry cannot spin; a note that keeps
// mismatching is failed after maxRevisionSyncAttempts so it cannot starve the
// rest of the queue either.
func (w *Worker) syncRevisionFromFile(ctx context.Context, job store.RenderJob, front note.Front) error {
	attempts := w.bumpRevisionAttempts(job.NoteID)
	if attempts >= maxRevisionSyncAttempts {
		w.clearRevisionAttempts(job.NoteID)
		slog.Error("render worker: revision out of sync", "note", job.NoteID,
			"row_revision", job.Revision, "file_revision", front.Revision, "attempts", attempts)
		return w.fail(ctx, job, errors.New(revisionOutOfSyncMessage))
	}

	updatedAt := front.UpdatedAt
	if updatedAt.IsZero() {
		// A zero front-matter timestamp would pin the row at the head of
		// ORDER BY updated_at; record the repair time instead.
		updatedAt = time.Now().UTC()
	}
	fctx, cancel := finalContext(ctx)
	synced, err := w.db.SyncRevisionFromFile(fctx, job.NoteID, job.Revision, front.Revision, updatedAt, front.Title)
	cancel()
	switch {
	case err != nil:
		slog.Warn("render worker: sync revision from file", "note", job.NoteID,
			"row_revision", job.Revision, "file_revision", front.Revision, "error", err)
	case synced:
		slog.Info("render worker: resynced note index from note.md", "note", job.NoteID,
			"row_revision", job.Revision, "file_revision", front.Revision)
	default:
		// The CAS refused: another writer moved the row while it was rendering.
		// The requeue below is a no-op unless the row is still rendering, and the
		// next claim sees whichever state won.
		slog.Debug("render worker: revision sync refused", "note", job.NoteID,
			"row_revision", job.Revision, "file_revision", front.Revision)
	}
	return w.requeue(ctx, job)
}

// bumpRevisionAttempts counts one consecutive mismatch for the note and returns
// the new total.
func (w *Worker) bumpRevisionAttempts(id string) int {
	w.attemptsMu.Lock()
	defer w.attemptsMu.Unlock()
	if w.attempts == nil {
		w.attempts = make(map[string]int)
	}
	w.attempts[id]++
	return w.attempts[id]
}

// clearRevisionAttempts forgets a note's mismatch streak after a render (or the
// failure that ends the streak) so the next drift starts with a fresh budget.
func (w *Worker) clearRevisionAttempts(id string) {
	w.attemptsMu.Lock()
	defer w.attemptsMu.Unlock()
	delete(w.attempts, id)
}

// finalContext detaches a terminal DB write from shutdown cancellation: losing
// the worker must not leave a finished job in rendering. The timeout bounds the
// delay Run can spend while stopping.
func finalContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

// boundError renders err for render_error: single-line-ish, valid UTF-8, and at
// most maxRenderErrorBytes bytes without splitting a rune.
func boundError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(err.Error())
	if len(msg) <= maxRenderErrorBytes {
		return msg
	}
	cut := maxRenderErrorBytes
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut] + "…"
}
