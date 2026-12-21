package httpapi

// Collection capability links: an account may publish one tag through a
// capability URL. The link is shown in full only when it is created or
// replaced; listing shows type and times. These routes are authenticated and
// only manage links. Anonymous collection reading is a separate feature.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"notebook/internal/auth"
	"notebook/internal/store"
)

const (
	// tagShareTokenPrefix distinguishes collection capabilities from the
	// legacy single-note "sh_" links.
	tagShareTokenPrefix = "ct_"
	// tagShareShortLifetime is the only finite lifetime exposed by the API.
	tagShareShortLifetime = "30m"
	// tagShareLongLifetime means the link does not expire until revoked.
	tagShareLongLifetime = "long"
	// tagShareCollectionPathPrefix is the future anonymous collection route.
	// Task 4 returns the path but does not register that route.
	tagShareCollectionPathPrefix = "/collections/"
)

type tagShareCreateResponse struct {
	ID        string     `json:"id"`
	URL       string     `json:"url"`
	Path      string     `json:"path"`
	CreatedAt time.Time  `json:"createdAt"`
	ExpiresAt *time.Time `json:"expiresAt"`
}

type tagShareItem struct {
	ID        string     `json:"id"`
	Lifetime  string     `json:"lifetime"`
	CreatedAt time.Time  `json:"createdAt"`
	ExpiresAt *time.Time `json:"expiresAt"`
}

type tagShareListResponse struct {
	Items []tagShareItem `json:"items"`
}

// newTagShareToken mints a capability token and its storage digest. Only the
// digest is passed to the store; the raw token leaves the process once.
func newTagShareToken() (raw, digest string, err error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", "", err
	}
	raw = tagShareTokenPrefix + base64.RawURLEncoding.EncodeToString(buf[:])
	sum := sha256.Sum256([]byte(raw))
	return raw, hex.EncodeToString(sum[:]), nil
}

func tagShareResponse(r *http.Request, share store.TagShare, raw string) tagShareCreateResponse {
	path := tagShareCollectionPathPrefix + raw + "/"
	return tagShareCreateResponse{
		ID:        share.ID,
		URL:       shareURL(r, path),
		Path:      path,
		CreatedAt: share.CreatedAt,
		ExpiresAt: share.ExpiresAt,
	}
}

func tagShareLifetime(share store.TagShare) string {
	if share.ExpiresAt == nil {
		return tagShareLongLifetime
	}
	return tagShareShortLifetime
}

func decodeTagShareCreate(w http.ResponseWriter, r *http.Request) (string, bool) {
	var req struct {
		Lifetime *string `json:"lifetime"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, tagRequestLimit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "tag share request body is too large")
			return "", false
		}
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be a JSON object with a lifetime")
		return "", false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be a single JSON object")
		return "", false
	}
	if req.Lifetime == nil {
		writeError(w, http.StatusBadRequest, "invalid_lifetime", "lifetime must be \"30m\" or \"long\"")
		return "", false
	}
	return *req.Lifetime, true
}

func writeTagShareError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrTagShareNotReplaceable):
		writeError(w, http.StatusConflict, "tag_share_not_replaceable", "only an active long-lived link can be replaced")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "tag share not found")
	default:
		slog.Error("tag share operation failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
	}
}

// handleTagShares serves GET and POST /api/tags/{tagID}/shares.
func (s *Server) handleTagShares(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !requireMethods(w, r, http.MethodGet, http.MethodPost) {
		return
	}
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if r.Method == http.MethodPost {
		s.createTagShare(w, r, u)
		return
	}
	s.listTagShares(w, r, u)
}

func (s *Server) listTagShares(w http.ResponseWriter, r *http.Request, u auth.User) {
	now := time.Now().UTC()
	shares, err := s.db.ListTagShares(r.Context(), u.ID, r.PathValue("tagID"), now)
	if err != nil {
		writeTagShareError(w, err)
		return
	}
	items := make([]tagShareItem, 0, len(shares))
	for _, share := range shares {
		items = append(items, tagShareItem{
			ID:        share.ID,
			Lifetime:  tagShareLifetime(share),
			CreatedAt: share.CreatedAt,
			ExpiresAt: share.ExpiresAt,
		})
	}
	writeNoteJSON(w, http.StatusOK, tagShareListResponse{Items: items})
}

func (s *Server) createTagShare(w http.ResponseWriter, r *http.Request, u auth.User) {
	lifetime, ok := decodeTagShareCreate(w, r)
	if !ok {
		return
	}
	tagID := r.PathValue("tagID")
	now := time.Now().UTC()
	var expiresAt *time.Time
	switch lifetime {
	case tagShareShortLifetime:
		expiry := now.Add(store.ShareTTL)
		expiresAt = &expiry
	case tagShareLongLifetime:
	default:
		writeError(w, http.StatusBadRequest, "invalid_lifetime", "lifetime must be \"30m\" or \"long\"")
		return
	}
	raw, digest, err := newTagShareToken()
	if err != nil {
		writeTagShareError(w, err)
		return
	}

	// Link creation must not interleave with tag adds or exposure checks for
	// the same account: the account lock is ordered before note locks.
	unlock := s.lockTagWrites(u.ID)
	defer unlock()
	if _, err := s.db.GetTag(r.Context(), u.ID, tagID); err != nil {
		writeTagShareError(w, err)
		return
	}
	share, err := s.db.CreateTagShare(r.Context(), u.ID, tagID, digest, now, expiresAt)
	if err != nil {
		writeTagShareError(w, err)
		return
	}
	writeNoteJSON(w, http.StatusCreated, tagShareResponse(r, share, raw))
}

// handleTagShareRevoke serves DELETE /api/tags/{tagID}/shares/{shareID}.
func (s *Server) handleTagShareRevoke(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !requireMethods(w, r, http.MethodDelete) {
		return
	}
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	err := s.db.RevokeTagShare(r.Context(), u.ID, r.PathValue("tagID"), r.PathValue("shareID"), time.Now().UTC())
	if err != nil {
		writeTagShareError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleTagShareReplace serves POST /api/tags/{tagID}/shares/{shareID}/replace.
func (s *Server) handleTagShareReplace(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !requireMethods(w, r, http.MethodPost) {
		return
	}
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	raw, digest, err := newTagShareToken()
	if err != nil {
		writeTagShareError(w, err)
		return
	}
	now := time.Now().UTC()
	unlock := s.lockTagWrites(u.ID)
	defer unlock()
	share, err := s.db.ReplaceTagShare(r.Context(), u.ID, r.PathValue("tagID"), r.PathValue("shareID"), digest, now)
	if err != nil {
		writeTagShareError(w, err)
		return
	}
	writeNoteJSON(w, http.StatusCreated, tagShareResponse(r, share, raw))
}
