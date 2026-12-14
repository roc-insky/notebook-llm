package render

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"path/filepath"
	"strings"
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
	// in chunks instead of risking a timeout that would fail the page.
	mermaidBatchSize = 20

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
func (w *Worker) Run(ctx context.Context) {
	if w.db == nil {
		slog.Error("render worker: no database")
		return
	}
	if n, err := w.db.ResetRendering(ctx); err != nil {
		if ctx.Err() != nil {
			return
		}
		slog.Error("render worker: reset rendering", "error", err)
	} else if n > 0 {
		slog.Info("render worker: requeued interrupted renders", "notes", n)
	}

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

// wait blocks until there is a reason to poll again.
func (w *Worker) wait(ctx context.Context) {
	d := w.pollInterval
	if d <= 0 {
		d = defaultPollInterval
	}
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

	body, mermaidSrcs, err := Markdown([]byte(doc.Body))
	if err != nil {
		return w.fail(ctx, job, fmt.Errorf("markdown: %w", err))
	}

	svgs, err := w.renderDiagrams(ctx, mermaidSrcs)
	if err != nil {
		if ctx.Err() != nil {
			return w.requeue(ctx, job)
		}
		return w.fail(ctx, job, err)
	}

	page := Page(injectMermaid(body, mermaidSrcs, svgs), CSS(), doc.Front.Title)

	// CAS before writing: if note.md changed while rendering, the page is for
	// content that no longer exists, so do not touch the artifact at all.
	current, err := note.Read(notePath)
	if err != nil {
		return w.fail(ctx, job, fmt.Errorf("re-read note.md: %w", err))
	}
	if current.Front.Revision != job.Revision {
		return w.requeue(ctx, job)
	}

	indexPath := filepath.Join(dir, "index.html")
	if err := note.WriteFileAtomic(indexPath, page, 0o600); err != nil {
		return w.fail(ctx, job, fmt.Errorf("write index.html: %w", err))
	}

	// CAS after writing: the DB update is conditional on the row still being at
	// the rendered revision, so a save that landed between the re-read and the
	// rename can never mark a newer revision ready with this artifact.
	fctx, cancel := finalContext(ctx)
	ok, err := w.db.MarkRenderReady(fctx, job)
	cancel()
	if err != nil {
		return err
	}
	if !ok {
		// The CAS refused: a save landed after the pre-write check. The row is
		// still rendering at a newer revision; requeue it and let the next claim
		// build the fresh artifact.
		return w.requeue(ctx, job)
	}
	return nil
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
		if len(svgs) != len(chunk) {
			return nil, fmt.Errorf("mermaid: renderer returned %d results for %d diagrams", len(svgs), len(chunk))
		}
		out = append(out, svgs...)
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
	msg := boundError(cause)
	slog.Warn("render failed", "note", job.NoteID, "revision", job.Revision, "error", msg)
	fctx, cancel := finalContext(ctx)
	defer cancel()
	return w.db.MarkRenderFailed(fctx, job, msg)
}

// requeue puts the claimed row back in the queue. It is used when the content
// moved on or the worker is shutting down; neither is a failure.
func (w *Worker) requeue(ctx context.Context, job store.RenderJob) error {
	fctx, cancel := finalContext(ctx)
	defer cancel()
	return w.db.MarkRenderQueued(fctx, job.NoteID)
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
