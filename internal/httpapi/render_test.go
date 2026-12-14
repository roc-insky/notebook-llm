package httpapi_test

import (
	"context"
	"database/sql"
	"net/http"
	"testing"
)

// renderRow is the slice of notes the render endpoint owns.
func renderRow(t *testing.T, e *testEnv, id string) (status string, errText sql.NullString) {
	t.Helper()
	err := e.DB.QueryRowContext(context.Background(),
		"SELECT render_status, render_error FROM notes WHERE id = ?", id).Scan(&status, &errText)
	if err != nil {
		t.Fatalf("read render row %s: %v", id, err)
	}
	return status, errText
}

func markFailed(t *testing.T, e *testEnv, id string) {
	t.Helper()
	if _, err := e.DB.Exec(context.Background(),
		"UPDATE notes SET render_status = 'failed', render_error = 'old failure' WHERE id = ?", id); err != nil {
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

	// Only POST is accepted.
	rec = serveAs(e, alice, http.MethodGet, target)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d, want 405", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != http.MethodPost {
		t.Fatalf("Allow = %q, want POST", got)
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
