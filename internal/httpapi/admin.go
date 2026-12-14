package httpapi

// Administrative API: user administration and the audit trail.
//
// Every route here is mounted behind auth.RequireAdmin. The handlers do four
// things in this order: validate the request, perform the mutation, record it in
// the audit log (best effort), reply. A mutation is never undone because the
// audit insert failed — the audit log is an operational record, and losing a
// password reset because a log write failed would lock the user out for no
// security gain. The failure is logged instead.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"notebook/internal/auth"
	"notebook/internal/store"
)

// adminMaxBody bounds an admin request body. The payloads here are tiny; the
// bound exists so a broken client cannot make the server allocate arbitrarily.
const adminMaxBody = 1 << 20

// usernamePattern matches the names the login form accepts: short, lowercase,
// no spaces. It is repeated from the store's invariant rather than centralised
// because the login handler only trims an existing name and validating a name
// that is already stored would be dead code there.
var usernamePattern = regexp.MustCompile(`^[a-z0-9_-]+$`)

// tempPasswordAlphabet is RFC 4648 base32 without padding. len == 32 divides 256
// evenly, so masking a random byte with 0x1f selects uniformly; no rejection
// sampling is needed.
const (
	tempPasswordAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	tempPasswordLen      = 20
)

// auditListLimit is the hard cap on GET /api/audit.
const auditListLimit = 200

// adminUserItem is the wire shape of one account. It exists so a store.User
// (which carries the password hash) can never be encoded by accident.
type adminUserItem struct {
	ID          string  `json:"id"`
	Username    string  `json:"username"`
	Role        string  `json:"role"`
	Disabled    bool    `json:"disabled"`
	CreatedAt   string  `json:"createdAt"`
	LastLoginAt *string `json:"lastLoginAt"`
}

func newAdminUserItem(u store.User) adminUserItem {
	item := adminUserItem{
		ID:        u.ID,
		Username:  u.Username,
		Role:      u.Role,
		Disabled:  u.Disabled,
		CreatedAt: formatAPITime(u.CreatedAt),
	}
	if !u.LastLoginAt.IsZero() {
		at := formatAPITime(u.LastLoginAt)
		item.LastLoginAt = &at
	}
	return item
}

// formatAPITime renders a timestamp the way the rest of the API does: UTC,
// second precision, RFC 3339.
func formatAPITime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// writeJSONNoStore writes a JSON response that must never be cached: it carries
// account data or freshly minted credentials.
func writeJSONNoStore(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// newTempPassword returns a temporary password for a freshly created or reset
// account: 20 characters from crypto/rand, i.e. exactly 100 bits of entropy. It
// is shown to the acting administrator once and never stored or logged in clear.
func newTempPassword() (string, error) {
	var raw [tempPasswordLen]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	out := make([]byte, tempPasswordLen)
	for i, b := range raw {
		out[i] = tempPasswordAlphabet[b&0x1f]
	}
	return string(out), nil
}

// normalizeUsername trims and validates a requested name. An empty result with
// a nil error is impossible; the caller treats any error as a 400.
func normalizeUsername(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if len(name) < 3 || len(name) > 32 {
		return "", false
	}
	if !usernamePattern.MatchString(name) {
		return "", false
	}
	return name, true
}

// parseRole maps a requested role onto the two roles the schema allows. An
// empty role means an ordinary member.
func parseRole(role string) (string, bool) {
	switch role {
	case "", store.RoleUser:
		return store.RoleUser, true
	case store.RoleAdmin:
		return store.RoleAdmin, true
	default:
		return "", false
	}
}

// newUserID returns the primary key for a created account. The store requires
// an explicit id; a random one keeps concurrent creates from colliding without
// relying on the username (which could be renamed in a future schema).
func newUserID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "u-" + hex.EncodeToString(raw[:]), nil
}

// recordAudit writes one audit row. A failure is logged and swallowed: the
// mutation it describes has already been committed, and failing the request now
// would tell the caller nothing changed when it did.
func (s *Server) recordAudit(r *http.Request, actorID, action, targetID string) {
	if err := s.db.AppendAudit(r.Context(), actorID, action, targetID); err != nil {
		log.Printf("httpapi: audit %s on %s by %s: %v", action, targetID, actorID, err)
	}
}

// handleAdminUsers serves /api/admin/users: list every account, or create one.
func (s *Server) handleAdminUsers(w http.ResponseWriter, r *http.Request) {
	if !requireMethods(w, r, http.MethodGet, http.MethodPost) {
		return
	}
	if r.Method == http.MethodGet {
		s.listAdminUsers(w, r)
		return
	}
	s.createAdminUser(w, r)
}

func (s *Server) listAdminUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.db.ListUsers(r.Context())
	if err != nil {
		log.Printf("httpapi: list users: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	items := make([]adminUserItem, 0, len(users))
	for _, u := range users {
		items = append(items, newAdminUserItem(u))
	}
	writeJSONNoStore(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) createAdminUser(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Role     string `json:"role"`
	}
	if !decodeAdminJSON(w, r, &req) {
		return
	}
	username, ok := normalizeUsername(req.Username)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_username", "username must be 3-32 characters of a-z, 0-9, _ or -")
		return
	}
	role, ok := parseRole(req.Role)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_role", "role must be user or admin")
		return
	}

	tempPassword, err := newTempPassword()
	if err != nil {
		log.Printf("httpapi: temp password: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	hash, err := auth.HashPassword(tempPassword)
	if err != nil {
		log.Printf("httpapi: hash temp password: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	id, err := newUserID()
	if err != nil {
		log.Printf("httpapi: user id: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	u := store.User{ID: id, Username: username, Hash: hash, Role: role, CreatedAt: time.Now().UTC()}
	if err := s.db.CreateUser(r.Context(), u); err != nil {
		if errors.Is(err, store.ErrDuplicate) {
			writeError(w, http.StatusConflict, "username_taken", "username already exists")
			return
		}
		log.Printf("httpapi: create user %q: %v", username, err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.recordAudit(r, actorFrom(r), store.AuditCreateUser, u.ID)

	writeJSONNoStore(w, http.StatusCreated, struct {
		ID           string `json:"id"`
		Username     string `json:"username"`
		Role         string `json:"role"`
		TempPassword string `json:"tempPassword"`
	}{ID: u.ID, Username: u.Username, Role: u.Role, TempPassword: tempPassword})
}

// handleAdminUser serves PATCH /api/admin/users/{id}: reset the password or
// enable/disable the account. At most one change per request keeps the audit
// row unambiguous.
func (s *Server) handleAdminUser(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPatch) {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusNotFound, "not_found", "user not found")
		return
	}
	var req struct {
		ResetPassword *bool `json:"resetPassword"`
		Disabled      *bool `json:"disabled"`
	}
	if !decodeAdminJSON(w, r, &req) {
		return
	}
	switch {
	case req.ResetPassword != nil && req.Disabled != nil:
		writeError(w, http.StatusBadRequest, "invalid_request", "send at most one of resetPassword or disabled")
		return
	case req.ResetPassword != nil:
		if !*req.ResetPassword {
			writeError(w, http.StatusBadRequest, "invalid_request", "resetPassword must be true")
			return
		}
		s.resetAdminPassword(w, r, id)
	case req.Disabled != nil:
		s.setAdminDisabled(w, r, id, *req.Disabled)
	default:
		writeError(w, http.StatusBadRequest, "invalid_request", "send one of resetPassword or disabled")
	}
}

func (s *Server) resetAdminPassword(w http.ResponseWriter, r *http.Request, id string) {
	// Resolve the target first so an unknown id never deletes sessions or
	// returns a temp password for a user that does not exist.
	if _, err := s.db.UserByID(r.Context(), id); err != nil {
		s.adminStoreError(w, "reset password", id, err)
		return
	}

	tempPassword, err := newTempPassword()
	if err != nil {
		log.Printf("httpapi: temp password: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	hash, err := auth.HashPassword(tempPassword)
	if err != nil {
		log.Printf("httpapi: hash temp password: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	// Revoke the old sessions before changing the hash: if the delete fails
	// nothing has changed yet, so the 500 is honest. Doing it the other way
	// round would leave a reset account with live sessions.
	if err := s.db.DeleteUserSessions(r.Context(), id); err != nil {
		s.adminStoreError(w, "delete sessions", id, err)
		return
	}
	if err := s.db.SetUserPassword(r.Context(), id, hash); err != nil {
		s.adminStoreError(w, "set password", id, err)
		return
	}
	s.recordAudit(r, actorFrom(r), store.AuditResetPassword, id)

	// The temporary password is returned exactly once, in this response. It is
	// never logged and never stored in clear.
	writeJSONNoStore(w, http.StatusOK, map[string]string{"tempPassword": tempPassword})
}

func (s *Server) setAdminDisabled(w http.ResponseWriter, r *http.Request, id string, disabled bool) {
	if err := s.db.SetUserDisabledGuarded(r.Context(), id, disabled); err != nil {
		if errors.Is(err, store.ErrLastAdmin) {
			writeError(w, http.StatusConflict, "last_admin", "cannot disable the last enabled administrator")
			return
		}
		s.adminStoreError(w, "set disabled", id, err)
		return
	}

	// Disabling already invalidates sessions at session resolution, but revoking
	// the rows keeps a stale cookie from lingering and is what the spec asks for.
	// A failure here cannot undo the disable, so it is logged, not fatal.
	if err := s.db.DeleteUserSessions(r.Context(), id); err != nil {
		log.Printf("httpapi: delete sessions of disabled user %q: %v", id, err)
	}

	action := store.AuditEnableUser
	if disabled {
		action = store.AuditDisableUser
	}
	s.recordAudit(r, actorFrom(r), action, id)

	u, err := s.db.UserByID(r.Context(), id)
	if err != nil {
		s.adminStoreError(w, "read user", id, err)
		return
	}
	writeJSONNoStore(w, http.StatusOK, newAdminUserItem(u))
}

// handleAudit serves GET /api/audit: the newest administrative actions, capped.
func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	limit := auditListLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be a positive integer")
			return
		}
		if n < limit {
			limit = n
		}
	}

	entries, err := s.db.ListAudit(r.Context(), limit)
	if err != nil {
		log.Printf("httpapi: list audit: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	items := make([]struct {
		At       string `json:"at"`
		ActorID  string `json:"actorId"`
		Action   string `json:"action"`
		TargetID string `json:"targetId"`
	}, 0, len(entries))
	for _, e := range entries {
		items = append(items, struct {
			At       string `json:"at"`
			ActorID  string `json:"actorId"`
			Action   string `json:"action"`
			TargetID string `json:"targetId"`
		}{At: formatAPITime(e.At), ActorID: e.ActorID, Action: e.Action, TargetID: e.TargetID})
	}
	writeJSONNoStore(w, http.StatusOK, map[string]any{"items": items})
}

// adminStoreError maps a store error onto the API: unknown ids are 404, anything
// else is a logged 500.
func (s *Server) adminStoreError(w http.ResponseWriter, op, id string, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "user not found")
		return
	}
	log.Printf("httpapi: admin %s for user %q: %v", op, id, err)
	writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
}

// decodeAdminJSON decodes a strict JSON request body. Unknown fields are an
// error, so a client cannot half-apply a shape the server does not understand
// (for example a role change this endpoint deliberately does not support).
func decodeAdminJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, adminMaxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body")
		return false
	}
	return true
}

// actorFrom returns the authenticated user's id. RequireAdmin guarantees one.
func actorFrom(r *http.Request) string {
	u, _ := auth.UserFrom(r.Context())
	return u.ID
}
