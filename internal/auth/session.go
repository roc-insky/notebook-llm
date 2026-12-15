package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// CookieName is the session cookie the browser carries.
const CookieName = "sid"

// ErrCrossOrigin reports a state-changing request whose Origin (or
// Sec-Fetch-Site) shows it came from another site.
var ErrCrossOrigin = errors.New("cross-origin request rejected")

// User is the authenticated principal handlers see. It carries only the fields
// the HTTP layer needs; the password hash stays in the store.
type User struct {
	ID       string
	Username string
	Role     string
}

type userContextKey struct{}

// WithUser returns ctx carrying u as the current user.
func WithUser(ctx context.Context, u User) context.Context {
	return context.WithValue(ctx, userContextKey{}, u)
}

// UserFrom returns the current user, if the session middleware authenticated
// one.
func UserFrom(ctx context.Context) (User, bool) {
	u, ok := ctx.Value(userContextKey{}).(User)
	return u, ok
}


// BearerToken returns the API token carried in an Authorization header, or ""
// when the request carries none. Only the standard "Bearer <token>" shape is
// accepted: the scheme is case-insensitive, the token is not. A malformed
// header is ignored so cookie authentication keeps working for browsers.
func BearerToken(r *http.Request) string {
	const scheme = "Bearer"
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(h) <= len(scheme) || !strings.EqualFold(h[:len(scheme)], scheme) {
		return ""
	}
	if h[len(scheme)] != ' ' && h[len(scheme)] != '	' {
		return ""
	}
	return strings.TrimSpace(h[len(scheme)+1:])
}

// RequireUser rejects requests without an authenticated user using the standard
// JSON error envelope.
func RequireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := UserFrom(r.Context()); !ok {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]string{
					"code":    "unauthorized",
					"message": "authentication required",
				},
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// CheckOrigin enforces same-origin semantics for state-changing requests.
// allowedHost overrides the request Host when the deployment sits behind a
// proxy; empty means "compare with r.Host".
//
// Accepted Origin shapes are exactly scheme://host[:port] with an http or
// https scheme, no userinfo, path, query or fragment. An absent Origin is
// allowed: curl, CLI clients and some proxies omit it, and the session cookie
// is SameSite=Lax in any case. A present Origin must match the Host, and
// Sec-Fetch-Site: cross-site is always rejected.
func CheckOrigin(r *http.Request, allowedHost string) error {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		return ErrCrossOrigin
	}

	origins, present := r.Header["Origin"]
	if !present {
		return nil
	}
	// Exactly one value. Multiple Origin headers are a smuggling attempt, and
	// a repeated header from a broken proxy must fail closed.
	if len(origins) != 1 {
		return ErrCrossOrigin
	}
	origin := strings.TrimSpace(origins[0])
	if origin == "" {
		return ErrCrossOrigin
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil ||
		(u.Scheme != "http" && u.Scheme != "https") ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return ErrCrossOrigin
	}

	want := allowedHost
	if want == "" {
		want = r.Host
	}
	if !strings.EqualFold(u.Host, want) {
		return ErrCrossOrigin
	}
	return nil
}

// SetSessionCookie writes the session cookie. Secure is requested only over
// TLS: the deployment is plain HTTP on loopback behind an ssh tunnel, so a
// hardcoded Secure flag would make the browser drop the cookie and login would
// silently fail.
func SetSessionCookie(w http.ResponseWriter, r *http.Request, token string, ttl time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   int(ttl / time.Second),
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteLaxMode,
	})
}

// ClearSessionCookie expires the session cookie with the same attributes used
// to set it, so browsers match and delete it.
func ClearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteLaxMode,
	})
}
