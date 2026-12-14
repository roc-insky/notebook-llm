package httpapi

// Administrative API: user administration and the audit trail.
//
// Every route here is mounted behind auth.RequireAdmin. The handlers validate
// the request, perform the mutation, then reply. Where the mutation is a
// password reset the audit row is part of the same store transaction
// (store.ResetUserPassword), so a reset is all-or-nothing. Elsewhere the row is
// an operational record appended after the mutation succeeded and only when the
// mutation actually changed something; a failed insert is logged rather than
// reported as a failed request.

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"notebook/internal/account"
	"notebook/internal/auth"
	"notebook/internal/store"
)

// adminMaxBody bounds an admin request body. The payloads here are tiny; the
// bound exists so a broken client cannot make the server allocate arbitrarily.
const adminMaxBody = 1 << 20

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
	username, err := account.NormalizeUsername(req.Username)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_username", "username must be 3-32 characters of a-z, 0-9, _ or -")
		return
	}
	role, ok := parseRole(req.Role)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_role", "role must be user or admin")
		return
	}

	tempPassword, err := account.NewTempPassword()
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
	id, err := account.NewUserID()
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

	tempPassword, err := account.NewTempPassword()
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

	// Password, sessions and audit commit together: a half-applied reset would
	// either leave the user logged out with the old password or hand back a
	// temporary password whose change was never recorded.
	if err := s.db.ResetUserPassword(r.Context(), id, hash, actorFrom(r)); err != nil {
		s.adminStoreError(w, "reset password", id, err)
		return
	}

	// The temporary password is returned exactly once, in this response. It is
	// never logged and never stored in clear.
	writeJSONNoStore(w, http.StatusOK, map[string]string{"tempPassword": tempPassword})
}

func (s *Server) setAdminDisabled(w http.ResponseWriter, r *http.Request, id string, disabled bool) {
	// Read before writing: the current state decides both whether this is a
	// no-op and whether there is anything to audit.
	before, err := s.db.UserByID(r.Context(), id)
	if err != nil {
		s.adminStoreError(w, "read user", id, err)
		return
	}
	if before.Disabled == disabled {
		// Nothing changed: no session revocation and no audit row. Recording a
		// disable that did not happen would make the trail lie.
		writeJSONNoStore(w, http.StatusOK, newAdminUserItem(before))
		return
	}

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

	u, err := s.db.UserByID(r.Context(), id)
	if err != nil {
		s.adminStoreError(w, "read user", id, err)
		return
	}
	item := newAdminUserItem(u)

	// The response is assembled from the committed state; only now is the
	// change real enough to audit. recordAudit is still best effort.
	action := store.AuditEnableUser
	if disabled {
		action = store.AuditDisableUser
	}
	s.recordAudit(r, actorFrom(r), action, id)

	writeJSONNoStore(w, http.StatusOK, item)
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
// An oversized body is 413 and a second JSON value after the first is 400:
// silently ignoring the tail could let a request mean two different things to
// two different readers.
func decodeAdminJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, adminMaxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if writeAdminDecodeError(w, err) {
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body")
		return false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if writeAdminDecodeError(w, err) {
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must be a single JSON object")
		return false
	}
	return true
}

// writeAdminDecodeError maps a body-limit overrun to 413 and reports whether it
// handled err. Every other decode error keeps the caller's 400 envelope.
func writeAdminDecodeError(w http.ResponseWriter, err error) bool {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body too large")
		return true
	}
	return false
}

// actorFrom returns the authenticated user's id. RequireAdmin guarantees one.
func actorFrom(r *http.Request) string {
	u, _ := auth.UserFrom(r.Context())
	return u.ID
}
