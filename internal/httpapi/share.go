package httpapi

// The anonymous side of share links: /s/{token}/ is a capability URL. The token
// in the path is the only credential, so these routes sit outside
// auth.RequireUser -- but they are not a second, looser way into the note tree.
// They resolve (owner, note) from the link and then reuse the same canonical-id,
// ownership, trash and asset-serving checks the /n/ routes use.

import (
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"

	"notebook/internal/store"
)

// shareLink resolves the {token} path value. Every failure that is the
// caller's fault is a 404: an unknown, expired, revoked or disabled-owner token
// must look the same, or the URL becomes an oracle for guessing tokens.
func (s *Server) shareLink(w http.ResponseWriter, r *http.Request) (store.ShareLink, bool) {
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return store.ShareLink{}, false
	}
	link, err := s.db.ResolveShareLink(r.Context(), r.PathValue("token"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return store.ShareLink{}, false
	case err != nil:
		slog.Error("resolve share link", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return store.ShareLink{}, false
	}
	return link, true
}

// handleShareRedirect serves /s/{token}: the page references its assets
// relatively, so the canonical URL ends in a slash.
func (s *Server) handleShareRedirect(w http.ResponseWriter, r *http.Request) {
	if !requireMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	// Resolve before redirecting: a dead token must not bounce to a dead page.
	if _, ok := s.shareLink(w, r); !ok {
		return
	}
	target := "/s/" + r.PathValue("token") + "/"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, target, http.StatusMovedPermanently)
}

// handleSharePage serves /s/{token}/, the rendered page behind the link.
func (s *Server) handleSharePage(w http.ResponseWriter, r *http.Request) {
	if !requireMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	link, ok := s.shareLink(w, r)
	if !ok {
		return
	}
	// The /s/{token}/ pattern matches the whole subtree; only its root is the
	// page. A deeper path is not a route (see handleShareAsset for assets).
	if r.URL.Path != "/s/"+r.PathValue("token")+"/" {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	doc, notePath, ok := s.loadArtifactNote(w, r, link.UserID, link.NoteID)
	if !ok {
		return
	}
	// The URL carries a secret. Without this, any asset the note embeds would
	// send the full share URL to a third-party host in its Referer header.
	w.Header().Set("Referrer-Policy", "no-referrer")
	s.serveArtifactPage(w, r, doc, filepath.Dir(notePath))
}

// handleShareAsset serves /s/{token}/assets/{name...}.
func (s *Server) handleShareAsset(w http.ResponseWriter, r *http.Request) {
	if !requireMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	link, ok := s.shareLink(w, r)
	if !ok {
		return
	}
	prefix := "/s/" + r.PathValue("token") + "/assets/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	doc, notePath, ok := s.loadArtifactNote(w, r, link.UserID, link.NoteID)
	if !ok {
		return
	}
	s.serveNoteAsset(w, r, doc, notePath, prefix, r.PathValue("name"), "no-cache")
}
