package httpapi

// API token management. Tokens are the password-less path for scripts: create
// one on the account page (or over this API with a session), then send
// "Authorization: Bearer <token>" on later requests. The raw value is shown
// once; only its hash is stored.

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"notebook/internal/auth"
	"notebook/internal/store"
)

// apiTokenItem is the JSON projection of a token row. It never carries the
// secret or its hash.
type apiTokenItem struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
}

type apiTokenListResponse struct {
	Items []apiTokenItem `json:"items"`
}

type createAPITokenRequest struct {
	Name string `json:"name"`
}

type createAPITokenResponse struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Prefix    string    `json:"prefix"`
	Token     string    `json:"token"`
	CreatedAt time.Time `json:"createdAt"`
}

func toAPITokenItem(t store.APIToken) apiTokenItem {
	return apiTokenItem{
		ID:         t.ID,
		Name:       t.Name,
		Prefix:     t.Prefix,
		CreatedAt:  t.CreatedAt,
		LastUsedAt: t.LastUsedAt,
	}
}

// handleAPITokens implements GET /api/tokens (list) and POST /api/tokens
// (create). Both require an authenticated principal; with a Bearer token the
// request itself can create another token, which is how a script rotates its
// credential without a password.
func (s *Server) handleAPITokens(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	switch r.Method {
	case http.MethodGet:
		tokens, err := s.db.ListAPITokens(r.Context(), u.ID)
		if err != nil {
			log.Printf("httpapi: list API tokens: %v", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		items := make([]apiTokenItem, 0, len(tokens))
		for _, t := range tokens {
			items = append(items, toAPITokenItem(t))
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_ = json.NewEncoder(w).Encode(apiTokenListResponse{Items: items})
	case http.MethodPost:
		name, ok := decodeCreateAPIToken(w, r)
		if !ok {
			return
		}
		token, tok, err := s.db.CreateAPIToken(r.Context(), u.ID, name)
		if err != nil {
			log.Printf("httpapi: create API token: %v", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(createAPITokenResponse{
			ID:        tok.ID,
			Name:      tok.Name,
			Prefix:    tok.Prefix,
			Token:     token,
			CreatedAt: tok.CreatedAt,
		})
	default:
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

// handleAPIToken implements DELETE /api/tokens/{id}. Revocation is permanent:
// the row stays with revoked_at set so last_used_at remains auditable.
func (s *Server) handleAPIToken(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if r.Method != http.MethodDelete {
		w.Header().Set("Allow", "DELETE")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if err := s.db.RevokeAPIToken(r.Context(), u.ID, r.PathValue("id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "token not found")
			return
		}
		log.Printf("httpapi: revoke API token: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// decodeCreateAPIToken reads a single strict JSON object. The name is required
// so the account page and the API both produce a list a human can read.
func decodeCreateAPIToken(w http.ResponseWriter, r *http.Request) (string, bool) {
	var body createAPITokenRequest
	r.Body = http.MaxBytesReader(w, r.Body, loginBodyLimit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body too large")
			return "", false
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body")
		return "", false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must be a single JSON object")
		return "", false
	}
	name := strings.TrimSpace(body.Name)
	if name == "" || utf8.RuneCountInString(name) > store.APITokenNameMaxRunes {
		writeError(w, http.StatusBadRequest, "invalid_name", "token name must be 1-80 characters")
		return "", false
	}
	return name, true
}
