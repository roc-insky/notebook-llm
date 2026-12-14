package httpapi

import (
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
	if !requireMethod(w, r, http.MethodPost) {
		return
	}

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
