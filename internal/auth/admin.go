package auth

// Admin authorisation. Administrator-only routes are guarded twice: the
// mux-wide withSession wrapper resolves the session cookie into the request
// context, and RequireAdmin proves that principal is an administrator. Keeping
// the two checks separate means a member who reaches an admin route gets 403
// (the route exists, this caller may not use it) instead of the 404 that a
// hidden route would produce, and an anonymous caller still gets 401.

import (
	"encoding/json"
	"net/http"

	"notebook/internal/store"
)

// RequireAdmin rejects callers that are not signed in (401) or not
// administrators (403).
//
// It does not resolve the session itself: it requires a session already
// established by the mux-wide withSession wrapper, which runs before every
// route and stores the authenticated user on the request context. Mount it
// bare on the mux:
//
//	mux.Handle("/api/admin/users", auth.RequireAdmin(h))
//
// Wrapping it in RequireUser as well would suggest this handler owns session
// resolution, which it does not.
func RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, ok := UserFrom(r.Context())
		if !ok {
			writeAuthError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		if u.Role != store.RoleAdmin {
			writeAuthError(w, http.StatusForbidden, "forbidden", "administrator role required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// writeAuthError emits the API-wide error envelope. It mirrors the one in the
// HTTP layer; the auth package cannot import httpapi, so the shape is repeated
// here rather than shared.
func writeAuthError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"code": code, "message": message},
	})
}
