package httpapi

// Exposure confirmation for tag collection links. A note write that newly
// exposes a tag with a live collection link requires a short-lived, one-shot
// confirmation issued by this process. The confirmation binds the account, the
// operation, the target and its base revision, the actual change, and the set
// of active link IDs. The check runs under the account tag-write lock, so link
// creation cannot race the read-modify-write. If the link set shrinks (expiry
// or revocation) the old confirmation is still acceptable; a new link or a new
// exposed tag requires a fresh prompt.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"notebook/internal/note"
	"notebook/internal/store"
)

const (
	exposureConfirmationHeader = "X-Tag-Exposure-Confirmation"
	exposureConfirmationTTL    = 5 * time.Minute
	exposureMaxChallenges      = 1024
	exposureOperationCreate    = "create"
	exposureOperationUpdate    = "update"
	exposureOperationRestore   = "restore"
)

type exposureBinding struct {
	UserID       string
	Operation    string
	NoteID       string
	Revision     int
	ChangeDigest string
}

type exposureChallenge struct {
	Binding   exposureBinding
	Links     map[string]struct{}
	ExpiresAt time.Time
}

type exposureTagPayload struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Lifetimes []string `json:"lifetimes"`
}

type exposureErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type exposureConflictResponse struct {
	Error        exposureErrorBody    `json:"error"`
	Confirmation string               `json:"confirmation"`
	Tags         []exposureTagPayload `json:"tags"`
}

type exposureTagScope struct {
	ID        string
	Name      string
	Lifetimes []string
	LinkIDs   []string
}

func exposureLinkKey(tagID, shareID string) string {
	return tagID + "\x00" + shareID
}

func hashExposureConfirmation(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func exposureChangeDigest(doc note.Doc, tagIDs []string) string {
	ids := append([]string(nil), tagIDs...)
	sort.Strings(ids)
	h := sha256.New()
	writeExposureField(h, doc.Front.Title)
	writeExposureField(h, doc.Body)
	for _, id := range ids {
		writeExposureField(h, id)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func writeExposureField(h hash.Hash, value string) {
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(value)))
	_, _ = h.Write(size[:])
	_, _ = h.Write([]byte(value))
}

// exposureScopes resolves the given tags' live collection links. Tags without
// an active link are omitted: they are not exposed. Tags that no longer exist
// (or are not owned by this account) are skipped rather than blocking a save
// on a stale tag ID.
func (s *Server) exposureScopes(ctx context.Context, userID string, tagIDs []string, now time.Time) ([]exposureTagScope, error) {
	scopes := make([]exposureTagScope, 0, len(tagIDs))
	for _, tagID := range normalizedIDSet(tagIDs) {
		shares, err := s.db.ListTagShares(ctx, userID, tagID, now)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(shares) == 0 {
			continue
		}
		tag, err := s.db.GetTag(ctx, userID, tagID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		scope := exposureTagScope{ID: tag.ID, Name: tag.Name}
		var short, long bool
		for _, share := range shares {
			scope.LinkIDs = append(scope.LinkIDs, share.ID)
			if share.ExpiresAt == nil {
				long = true
			} else {
				short = true
			}
		}
		if short {
			scope.Lifetimes = append(scope.Lifetimes, tagShareShortLifetime)
		}
		if long {
			scope.Lifetimes = append(scope.Lifetimes, tagShareLongLifetime)
		}
		scopes = append(scopes, scope)
	}
	return scopes, nil
}

// confirmTagExposure enforces exposure confirmation for a note change. It must
// be called with the account tag-write lock held (before the note lock where
// both are needed) and before any file write. It returns true when the caller
// may proceed; false means it has already written the rejection response.
func (s *Server) confirmTagExposure(w http.ResponseWriter, r *http.Request, userID, operation, noteID string, revision int, next note.Doc, nextTagIDs, addedTagIDs []string) bool {
	now := time.Now().UTC()
	scopes, err := s.exposureScopes(r.Context(), userID, addedTagIDs, now)
	if err != nil {
		slog.Error("resolve tag exposure", "operation", operation, "note", noteID, "user", userID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return false
	}
	if len(scopes) == 0 {
		// Nothing is newly exposed.
		return true
	}

	binding := exposureBinding{
		UserID:       userID,
		Operation:    operation,
		NoteID:       noteID,
		Revision:     revision,
		ChangeDigest: exposureChangeDigest(next, nextTagIDs),
	}
	current := make(map[string]struct{})
	for _, scope := range scopes {
		for _, shareID := range scope.LinkIDs {
			current[exposureLinkKey(scope.ID, shareID)] = struct{}{}
		}
	}

	if raw := r.Header.Get(exposureConfirmationHeader); raw != "" {
		key := hashExposureConfirmation(raw)
		s.exposureMu.Lock()
		challenge, ok := s.exposureChallenges[key]
		if ok && now.Before(challenge.ExpiresAt) &&
			challenge.Binding == binding && exposureLinksWithin(current, challenge.Links) {
			// One-shot: a successful confirmation is consumed even though the
			// caller still has to commit the file.
			delete(s.exposureChallenges, key)
			s.exposureMu.Unlock()
			return true
		}
		if ok && !now.Before(challenge.ExpiresAt) {
			delete(s.exposureChallenges, key)
		}
		s.exposureMu.Unlock()
	}

	confirmation, err := s.issueExposureChallenge(binding, current, now)
	if err != nil {
		slog.Error("issue tag exposure confirmation", "operation", operation, "user", userID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return false
	}
	tags := make([]exposureTagPayload, 0, len(scopes))
	for _, scope := range scopes {
		tags = append(tags, exposureTagPayload{ID: scope.ID, Name: scope.Name, Lifetimes: scope.Lifetimes})
	}
	writeExposureConflict(w, confirmation, tags)
	return false
}

// exposureLinksWithin reports whether every currently active link was also
// active when the confirmation was issued. A strict subset (because links
// expired or were revoked) is allowed; any newly active link is not.
func exposureLinksWithin(current, bound map[string]struct{}) bool {
	for key := range current {
		if _, ok := bound[key]; !ok {
			return false
		}
	}
	return true
}

func (s *Server) issueExposureChallenge(binding exposureBinding, links map[string]struct{}, now time.Time) (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	raw := base64.RawURLEncoding.EncodeToString(buf[:])
	key := hashExposureConfirmation(raw)
	bound := make(map[string]struct{}, len(links))
	for link := range links {
		bound[link] = struct{}{}
	}

	s.exposureMu.Lock()
	defer s.exposureMu.Unlock()
	if s.exposureChallenges == nil {
		s.exposureChallenges = make(map[string]exposureChallenge)
	}
	for k, challenge := range s.exposureChallenges {
		if !now.Before(challenge.ExpiresAt) {
			delete(s.exposureChallenges, k)
		}
	}
	if len(s.exposureChallenges) >= exposureMaxChallenges {
		var (
			oldestKey string
			oldest    time.Time
		)
		for k, challenge := range s.exposureChallenges {
			if oldestKey == "" || challenge.ExpiresAt.Before(oldest) {
				oldestKey, oldest = k, challenge.ExpiresAt
			}
		}
		delete(s.exposureChallenges, oldestKey)
	}
	s.exposureChallenges[key] = exposureChallenge{
		Binding:   binding,
		Links:     bound,
		ExpiresAt: now.Add(exposureConfirmationTTL),
	}
	return raw, nil
}

func writeExposureConflict(w http.ResponseWriter, confirmation string, tags []exposureTagPayload) {
	body := exposureConflictResponse{
		Error: exposureErrorBody{
			Code:    "tag_exposure_confirmation_required",
			Message: "confirm that the affected tags have live collection links before saving",
		},
		Confirmation: confirmation,
		Tags:         tags,
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(body)
}
