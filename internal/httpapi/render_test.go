package httpapi_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"
)

// renderRow is the slice of notes the render endpoint owns.
func renderRow(t *testing.T, e *testEnv, id string) (status string, errText sql.NullString) {
	t.Helper()
	err := e.DB.QueryRowContext(context.Background(),
		"SELECT render_status, render_error FROM notes WHERE id = $1", id).Scan(&status, &errText)
	if err != nil {
		t.Fatalf("read render row %s: %v", id, err)
	}
	return status, errText
}

func markFailed(t *testing.T, e *testEnv, id string) {
	t.Helper()
	if _, err := e.DB.Exec(context.Background(),
		"UPDATE notes SET render_status = 'failed', render_error = 'old failure' WHERE id = $1", id); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
}

// TestRenderEndpointRequeuesOwnerOnly covers POST /api/notes/{id}/render: the
// only manual path out of failed, owner-only, and 404 for anything else.
func TestRenderEndpointRequeuesOwnerOnly(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "correct horse", "")
	bob := e.newUser("bob", "correct horse", "")
	created := e.createNote(alice, "标题", "正文")
	target := "/api/notes/" + created.ID + "/render"

	markFailed(t, e, created.ID)

	// Anonymous callers never reach the handler.
	rec := serve(e, newRequest(e, http.MethodPost, target))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous POST = %d, want 401", rec.Code)
	}
	if status, _ := renderRow(t, e, created.ID); status != "failed" {
		t.Fatalf("anonymous POST changed status to %q", status)
	}

	// Another signed-in user must not be able to see or requeue the note.
	rec = serveAs(e, bob, http.MethodPost, target)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("other user POST = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
	if status, _ := renderRow(t, e, created.ID); status != "failed" {
		t.Fatalf("other user POST changed status to %q", status)
	}

	// Only GET and POST are accepted; anything else advertises both.
	rec = serveAs(e, alice, http.MethodPut, target, "{}")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT = %d, want 405", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != "GET, POST" {
		t.Fatalf("Allow = %q, want GET, POST", got)
	}

	// The owner's POST requeues and clears the stale error.
	rec = serveAs(e, alice, http.MethodPost, target)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("owner POST = %d, want 202 (%s)", rec.Code, rec.Body.String())
	}
	status, errText := renderRow(t, e, created.ID)
	if status != "queued" {
		t.Fatalf("status = %q, want queued", status)
	}
	if errText.Valid {
		t.Fatalf("render_error = %q, want NULL", errText.String)
	}

	// Requeueing a note that is not failed is a no-op, not an error.
	rec = serveAs(e, alice, http.MethodPost, target)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("repeat POST = %d, want 202", rec.Code)
	}
	if status, _ := renderRow(t, e, created.ID); status != "queued" {
		t.Fatalf("repeat POST changed status to %q", status)
	}

	// Unknown notes are 404.
	missing := "/api/notes/01J2K3M4N5P6Q7R8S9T0V1W2X9/render"
	if rec := serveAs(e, alice, http.MethodPost, missing); rec.Code != http.StatusNotFound {
		t.Fatalf("missing note POST = %d, want 404", rec.Code)
	}

	// Deleted notes are 404 too: their renders no longer matter.
	if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+created.ID); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204", rec.Code)
	}
	if rec := serveAs(e, alice, http.MethodPost, target); rec.Code != http.StatusNotFound {
		t.Fatalf("deleted note POST = %d, want 404", rec.Code)
	}
}

// TestRenderStatusReportsEffectiveState covers GET /api/notes/{id}/render, the
// poll the editor runs after a save so the badge stops lying about "待更新".
func TestRenderStatusReportsEffectiveState(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "correct horse", "")
	bob := e.newUser("bob", "correct horse", "")
	created := e.createNote(alice, "标题", "正文")
	target := "/api/notes/" + created.ID + "/render"

	type payload struct {
		Revision         int    `json:"revision"`
		RenderedRevision int    `json:"renderedRevision"`
		Status           string `json:"status"`
		Error            string `json:"error"`
	}
	read := func() payload {
		t.Helper()
		rec := serveAs(e, alice, http.MethodGet, target)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET status = %d, want 200 (%s)", rec.Code, rec.Body.String())
		}
		var p payload
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatalf("decode status: %v (%s)", err, rec.Body.String())
		}
		return p
	}

	// A fresh note is queued and has never been rendered.
	if got := read(); got.Status != "queued" || got.RenderedRevision != -1 || got.Revision != 1 {
		t.Fatalf("fresh note status = %+v, want queued/-1/1", got)
	}

	// The worker finished the current revision: the artifact is trustworthy.
	if _, err := e.DB.Exec(context.Background(),
		"UPDATE notes SET render_status = 'ready', rendered_revision = 1 WHERE id = $1", created.ID); err != nil {
		t.Fatalf("mark ready: %v", err)
	}
	if got := read(); got.Status != "ready" || got.RenderedRevision != 1 {
		t.Fatalf("ready status = %+v, want ready/1", got)
	}

	// A save on top of a ready row leaves the row stale until the worker runs;
	// reporting "ready" here would tell the editor the old artifact is current.
	// Reproduce the race where the file moved to revision 2 but the index still
	// claims the old artifact is current.
	rec := serveAs(e, alice, http.MethodPut, "/api/notes/"+created.ID, `{"revision":1,"title":"标题","body":"改过的正文"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("save = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if _, err := e.DB.Exec(context.Background(),
		"UPDATE notes SET render_status = 'ready', rendered_revision = 1 WHERE id = $1", created.ID); err != nil {
		t.Fatalf("mark stale ready: %v", err)
	}
	if got := read(); got.Status != "queued" || got.Revision != 2 || got.RenderedRevision != 1 {
		t.Fatalf("stale status = %+v, want queued rev 2 rendered 1", got)
	}

	// Failures surface their message so the badge can explain itself.
	if _, err := e.DB.Exec(context.Background(),
		"UPDATE notes SET render_status = 'failed', render_error = 'chromium crashed' WHERE id = $1", created.ID); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	if got := read(); got.Status != "failed" || got.Error != "chromium crashed" {
		t.Fatalf("failed status = %+v", got)
	}

	// Owner-only: another user learns nothing, anonymous callers get 401.
	if rec := serveAs(e, bob, http.MethodGet, target); rec.Code != http.StatusNotFound {
		t.Fatalf("other user GET = %d, want 404", rec.Code)
	}
	if rec := serve(e, newRequest(e, http.MethodGet, target)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous GET = %d, want 401", rec.Code)
	}
}
