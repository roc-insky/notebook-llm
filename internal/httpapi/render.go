package httpapi

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"notebook/internal/auth"
	"notebook/internal/store"
)

// handleRender serves POST /api/notes/{id}/render: the only manual retry for a
// failed render. The worker owns the render columns; this handler only moves a
// failed row back to queued, which the worker's DB poll then picks up.
//
// It is owner-only by construction: resolveNote returns 404 for a note the
// caller does not own, so another user cannot even learn that it exists.
func (s *Server) handleRender(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.handleRenderStatus(w, r, u)
	case http.MethodPost:
		s.handleRenderQueue(w, r, u)
	default:
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

// renderStatus is the editor's poll target after a save: it answers whether the
// artifact on disk still matches the note, without re-reading the body.
type renderStatus struct {
	Revision         int    `json:"revision"`
	RenderedRevision int    `json:"renderedRevision"`
	Status           string `json:"status"`
	Error            string `json:"error"`
}

// handleRenderStatus serves GET /api/notes/{id}/render. The reported status is
// the effective one: a row still marked ready whose rendered_revision trails the
// file is reported as queued, because the artifact on disk is exactly one
// revision behind and the worker has work to do.
func (s *Server) handleRenderStatus(w http.ResponseWriter, r *http.Request, u auth.User) {
	doc, _, ok := s.resolveNote(w, r, u)
	if !ok {
		return
	}
	if doc.Front.DeletedAt != nil {
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return
	}

	state, err := s.db.RenderStateByID(r.Context(), doc.Front.ID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		// The note exists on disk (resolveNote proved it) but has no index row:
		// indexNote is best-effort, so this is a known, repairable state, not a
		// server error. Report "queued" — reindex or the next save restores the
		// row and the worker builds the artifact.
		state = store.RenderState{RenderedRevision: -1}
	case err != nil:
		slog.Error("read render state", "note", doc.Front.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	status := state.Status
	if status == "" {
		status = "queued"
	}
	if status == "ready" && state.RenderedRevision < doc.Front.Revision {
		status = "queued"
	}

	body := renderStatus{
		Revision:         doc.Front.Revision,
		RenderedRevision: state.RenderedRevision,
		Status:           status,
		Error:            state.RenderError,
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_ = json.NewEncoder(w).Encode(body)
}

// handleRenderQueue serves POST /api/notes/{id}/render: the only manual retry
// for a failed render. The worker owns the render columns; this handler only
// moves a failed row back to queued, which the worker's DB poll then picks up.
func (s *Server) handleRenderQueue(w http.ResponseWriter, r *http.Request, u auth.User) {
	doc, _, ok := s.resolveNote(w, r, u)
	if !ok {
		return
	}
	if doc.Front.DeletedAt != nil {
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return
	}
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	var err error
	if s.queue != nil {
		err = s.queue.Retry(doc.Front.ID)
	} else {
		err = s.db.EnqueueRender(r.Context(), doc.Front.ID)
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "note not found")
			return
		}
		slog.Error("enqueue render", "note", doc.Front.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	// 202: the render is queued, not finished. The client keeps polling the note
	// (or simply reloads /n/{id}) until the artifact appears.
	w.WriteHeader(http.StatusAccepted)
}
