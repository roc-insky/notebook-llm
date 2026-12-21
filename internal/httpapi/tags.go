package httpapi

// Tag catalog routes and the shared helpers note handlers use to resolve tag
// IDs against the caller's own catalog.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"sync"

	"notebook/internal/auth"
	"notebook/internal/store"
)

const tagRequestLimit = 1 << 16

type tagPayload struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type tagListResponse struct {
	Items []tagPayload `json:"items"`
}

func newTagPayload(t store.Tag) tagPayload {
	return tagPayload{ID: t.ID, Name: t.Name}
}

// lockTagWrites takes the per-account tag write lock. Tag deletes and explicit
// note tag writes hold it so a note cannot write a tag ID that is concurrently
// being deleted. Note handlers acquire this lock before the per-note lock.
func (s *Server) lockTagWrites(userID string) func() {
	m, _ := s.tagLocks.LoadOrStore(userID, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func decodeTagNameRequest(w http.ResponseWriter, r *http.Request) (string, bool) {
	var req struct {
		Name *string `json:"name"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, tagRequestLimit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "tag request body is too large")
			return "", false
		}
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be a JSON object with a name")
		return "", false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be a single JSON object")
		return "", false
	}
	if req.Name == nil {
		writeError(w, http.StatusBadRequest, "invalid_name", "name is required")
		return "", false
	}
	return *req.Name, true
}

func writeTagError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrInvalidTagName):
		writeError(w, http.StatusBadRequest, "invalid_name", "tag name must be 1-80 characters")
	case errors.Is(err, store.ErrDuplicate):
		writeError(w, http.StatusConflict, "tag_exists", "tag name already exists")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "tag not found")
	default:
		slog.Error("tag operation failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
	}
}

// handleTags serves GET and POST /api/tags.
func (s *Server) handleTags(w http.ResponseWriter, r *http.Request) {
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
		s.createTag(w, r, u)
		return
	}
	s.listTags(w, r, u)
}

// handleTag serves GET, PATCH and DELETE /api/tags/{tagID}.
func (s *Server) handleTag(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !requireMethods(w, r, http.MethodGet, http.MethodPatch, http.MethodDelete) {
		return
	}
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.getTag(w, r, u)
	case http.MethodPatch:
		s.renameTag(w, r, u)
	default:
		s.deleteTag(w, r)
	}
}

func (s *Server) listTags(w http.ResponseWriter, r *http.Request, u auth.User) {
	tags, err := s.db.ListTags(r.Context(), u.ID, r.URL.Query().Get("q"))
	if err != nil {
		writeTagError(w, err)
		return
	}
	items := make([]tagPayload, 0, len(tags))
	for _, tag := range tags {
		items = append(items, newTagPayload(tag))
	}
	writeNoteJSON(w, http.StatusOK, tagListResponse{Items: items})
}

func (s *Server) createTag(w http.ResponseWriter, r *http.Request, u auth.User) {
	name, ok := decodeTagNameRequest(w, r)
	if !ok {
		return
	}
	tag, err := s.db.CreateTag(r.Context(), u.ID, name)
	if err != nil {
		writeTagError(w, err)
		return
	}
	writeNoteJSON(w, http.StatusCreated, newTagPayload(tag))
}

func (s *Server) getTag(w http.ResponseWriter, r *http.Request, u auth.User) {
	tag, err := s.db.GetTag(r.Context(), u.ID, r.PathValue("tagID"))
	if err != nil {
		writeTagError(w, err)
		return
	}
	writeNoteJSON(w, http.StatusOK, newTagPayload(tag))
}

func (s *Server) renameTag(w http.ResponseWriter, r *http.Request, u auth.User) {
	name, ok := decodeTagNameRequest(w, r)
	if !ok {
		return
	}
	tag, err := s.db.RenameTag(r.Context(), u.ID, r.PathValue("tagID"), name)
	if err != nil {
		writeTagError(w, err)
		return
	}
	writeNoteJSON(w, http.StatusOK, newTagPayload(tag))
}

// deleteTag implements DELETE /api/tags/{tagID}. Deleting a tag removes its
// derived relations but never rewrites note.md files.
func (s *Server) deleteTag(w http.ResponseWriter, r *http.Request) {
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
	unlock := s.lockTagWrites(u.ID)
	defer unlock()

	if err := s.db.DeleteTag(r.Context(), u.ID, r.PathValue("tagID")); err != nil {
		writeTagError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// errInvalidTagIDs is returned by tagIDsField for anything except an array of
// strings. null is deliberately rejected: omitted and empty mean different
// things for note updates.
var errInvalidTagIDs = errors.New("tagIds must be an array of strings")

// tagIDsField records whether the request carried tagIds at all, so an omitted
// field can preserve existing tags while an explicit [] clears them.
type tagIDsField struct {
	set bool
	ids []string
}

func (f *tagIDsField) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errInvalidTagIDs
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return errInvalidTagIDs
	}
	ids := make([]string, 0, len(raw))
	for _, item := range raw {
		if bytes.Equal(bytes.TrimSpace(item), []byte("null")) {
			return errInvalidTagIDs
		}
		var id string
		if err := json.Unmarshal(item, &id); err != nil {
			return errInvalidTagIDs
		}
		ids = append(ids, id)
	}
	f.set = true
	f.ids = ids
	return nil
}

func normalizedIDSet(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// validateTagIDs checks every explicit tag ID against the caller's catalog.
// Duplicates are collapsed and the result is sorted. Any missing, foreign or
// deleted ID returns store.ErrNotFound, indistinguishable to the client.
func (s *Server) validateTagIDs(ctx context.Context, userID string, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return []string{}, nil
	}
	if s.db == nil {
		return nil, errors.New("tag catalog unavailable")
	}
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		if _, err := s.db.GetTag(ctx, userID, id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

// liveTagIDs returns the subset of ids that still exists in the caller's
// catalog, deduplicated and sorted. It is used for reads and for omitted-field
// updates, so orphan IDs left in files after a tag deletion are hidden and
// cleaned by the next normal save.
func (s *Server) liveTagIDs(ctx context.Context, userID string, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return []string{}, nil
	}
	if s.db == nil {
		return normalizedIDSet(ids), nil
	}
	tags, err := s.db.ListTags(ctx, userID, "")
	if err != nil {
		return nil, err
	}
	valid := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		valid[tag.ID] = struct{}{}
	}
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := valid[id]; !ok {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

func writeTagIDsError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusBadRequest, "invalid_tag", "tagIds contains an unknown or unavailable tag")
		return
	}
	slog.Error("validate note tags", "error", err)
	writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
}
