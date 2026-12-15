package httpapi

// Share link management. A share link is a capability URL for one note: mint it
// with a session (or a long-lived API token), hand the URL out, and anyone can
// read the rendered page and its assets for 30 minutes without an account.
//
// The raw token appears in exactly one response, here. Every other surface --
// the database, the list endpoint, the logs -- only ever sees its hash.

import (
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"notebook/internal/auth"
	"notebook/internal/store"
)

// shareLinkJSON is the create response. It is the only payload that carries
// token, path and url; the token is not recoverable afterwards.
type shareLinkJSON struct {
	ID        string    `json:"id"`
	NoteID    string    `json:"noteId"`
	Token     string    `json:"token"`
	Path      string    `json:"path"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// shareItemJSON is one row of the list response. It deliberately omits token,
// path and url: minting a new link is cheap, so the list does not need to
// replay an old capability.
type shareItemJSON struct {
	ID        string    `json:"id"`
	NoteID    string    `json:"noteId"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type shareListResponse struct {
	Items []shareItemJSON `json:"items"`
}

// handleNoteShare implements POST /api/notes/{id}/share.
func (s *Server) handleNoteShare(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !requireMethods(w, r, http.MethodPost) {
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

	token, link, err := s.db.CreateShareLink(r.Context(), u.ID, doc.Front.ID, store.ShareTTL)
	if err != nil {
		log.Printf("httpapi: create share link: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	path := "/s/" + token + "/"
	writeNoteJSON(w, http.StatusCreated, shareLinkJSON{
		ID:        link.ID,
		NoteID:    link.NoteID,
		Token:     token,
		Path:      path,
		URL:       shareURL(r, path),
		CreatedAt: link.CreatedAt,
		ExpiresAt: link.ExpiresAt,
	})
}

// handleNoteShares implements GET /api/notes/{id}/shares.
func (s *Server) handleNoteShares(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !requireMethods(w, r, http.MethodGet) {
		return
	}
	doc, _, ok := s.resolveNote(w, r, u)
	if !ok {
		return
	}

	links, err := s.db.ListShareLinks(r.Context(), u.ID, doc.Front.ID)
	if err != nil {
		log.Printf("httpapi: list share links: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	items := make([]shareItemJSON, 0, len(links))
	for _, l := range links {
		items = append(items, shareItemJSON{
			ID:        l.ID,
			NoteID:    l.NoteID,
			CreatedAt: l.CreatedAt,
			ExpiresAt: l.ExpiresAt,
		})
	}
	writeNoteJSON(w, http.StatusOK, shareListResponse{Items: items})
}

// handleNoteShareRevoke implements DELETE /api/notes/{id}/shares/{shareId}.
func (s *Server) handleNoteShareRevoke(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !requireMethods(w, r, http.MethodDelete) {
		return
	}
	doc, _, ok := s.resolveNote(w, r, u)
	if !ok {
		return
	}

	err := s.db.RevokeShareLink(r.Context(), u.ID, doc.Front.ID, r.PathValue("shareId"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "not found")
	case err != nil:
		log.Printf("httpapi: revoke share link: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// shareURL builds the absolute URL for a share path. It is best effort: behind
// a TLS-terminating proxy the scheme comes from X-Forwarded-Proto, and the host
// is whatever Host says. path is the value that is always correct, so clients
// that need certainty should join it to their own base URL.
func shareURL(r *http.Request, path string) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host + path
}
