package auth_test

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"notebook/internal/auth"
)

func TestCheckOrigin(t *testing.T) {
	cases := []struct {
		name        string
		host        string
		origin      string
		hasOrigin   bool
		secFetch    string
		allowedHost string
		wantErr     bool
	}{
		{name: "absent origin is allowed for CLI and proxies", host: "127.0.0.1:8087"},
		{name: "same origin", host: "127.0.0.1:8087", origin: "http://127.0.0.1:8087", hasOrigin: true},
		{name: "same origin behind TLS proxy", host: "127.0.0.1:8087", origin: "https://127.0.0.1:8087", hasOrigin: true},
		{name: "localhost host", host: "localhost:8087", origin: "http://localhost:8087", hasOrigin: true},
		{name: "host comparison is case-insensitive", host: "LocalHost:8087", origin: "http://localhost:8087", hasOrigin: true},
		{name: "different host", host: "127.0.0.1:8087", origin: "http://evil.example", hasOrigin: true, wantErr: true},
		{name: "different port", host: "127.0.0.1:8087", origin: "http://127.0.0.1:9999", hasOrigin: true, wantErr: true},
		{name: "suffix trick", host: "127.0.0.1:8087", origin: "http://127.0.0.1:8087.evil.example", hasOrigin: true, wantErr: true},
		{name: "null origin", host: "127.0.0.1:8087", origin: "null", hasOrigin: true, wantErr: true},
		{name: "malformed origin", host: "127.0.0.1:8087", origin: "http://", hasOrigin: true, wantErr: true},
		{name: "non-http scheme", host: "127.0.0.1:8087", origin: "ftp://127.0.0.1:8087", hasOrigin: true, wantErr: true},
		{name: "userinfo in origin", host: "127.0.0.1:8087", origin: "http://user@127.0.0.1:8087", hasOrigin: true, wantErr: true},
		{name: "origin with path", host: "127.0.0.1:8087", origin: "http://127.0.0.1:8087/evil", hasOrigin: true, wantErr: true},
		{name: "origin with query", host: "127.0.0.1:8087", origin: "http://127.0.0.1:8087/?x=1", hasOrigin: true, wantErr: true},
		{name: "present but empty origin", host: "127.0.0.1:8087", origin: "", hasOrigin: true, wantErr: true},
		{name: "sec-fetch-site cross-site", host: "127.0.0.1:8087", origin: "http://127.0.0.1:8087", hasOrigin: true, secFetch: "cross-site", wantErr: true},
		{name: "sec-fetch-site cross-site without origin", host: "127.0.0.1:8087", secFetch: "cross-site", wantErr: true},
		{name: "sec-fetch-site same-origin", host: "127.0.0.1:8087", origin: "http://127.0.0.1:8087", hasOrigin: true, secFetch: "same-origin"},
		{name: "sec-fetch-site same-site", host: "127.0.0.1:8087", origin: "http://127.0.0.1:8087", hasOrigin: true, secFetch: "same-site"},
		{name: "explicit allowed host wins over request host", host: "backend:8087", origin: "https://nb.example:8087", hasOrigin: true, allowedHost: "nb.example:8087"},
		{name: "explicit allowed host mismatch", host: "nb.example:8087", origin: "https://nb.example:8087", hasOrigin: true, allowedHost: "other.example:8087", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/login", nil)
			r.Host = tc.host
			if tc.hasOrigin {
				r.Header.Set("Origin", tc.origin)
			}
			if tc.secFetch != "" {
				r.Header.Set("Sec-Fetch-Site", tc.secFetch)
			}
			err := auth.CheckOrigin(r, tc.allowedHost)
			if tc.wantErr && err == nil {
				t.Fatal("want cross-origin rejection, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected rejection: %v", err)
			}
			if tc.wantErr && err != nil && !strings.Contains(err.Error(), "cross-origin") {
				t.Fatalf("error %q does not identify a cross-origin request", err)
			}
		})
	}
}

func TestCheckOriginRejectsMultipleOriginHeaders(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/api/login", nil)
	r.Host = "127.0.0.1:8087"
	// A single request must carry at most one Origin value; duplicates are a
	// smuggling attempt, not a same-origin request.
	r.Header.Add("Origin", "http://127.0.0.1:8087")
	r.Header.Add("Origin", "http://127.0.0.1:8087")
	if err := auth.CheckOrigin(r, ""); err == nil {
		t.Fatal("multiple Origin headers accepted")
	}
}

func TestRequireUserRejectsMissingUser(t *testing.T) {
	called := false
	h := auth.RequireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/me", nil))

	if called {
		t.Fatal("handler ran without an authenticated user")
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want JSON", ct)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	if body.Error.Code != "unauthorized" || body.Error.Message == "" {
		t.Fatalf("error envelope = %+v", body.Error)
	}
}

func TestRequireUserPassesUserThrough(t *testing.T) {
	want := auth.User{ID: "u1", Username: "alice", Role: "admin"}
	var got auth.User
	var ok bool
	called := false
	h := auth.RequireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		got, ok = auth.UserFrom(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	req = req.WithContext(auth.WithUser(req.Context(), want))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if !called {
		t.Fatal("handler did not run with a user in the context")
	}
	if !ok || got != want {
		t.Fatalf("UserFrom = %+v, %v; want %+v", got, ok, want)
	}
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
}

func TestUserFromAbsentIsFalse(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if u, ok := auth.UserFrom(req.Context()); ok || u != (auth.User{}) {
		t.Fatalf("UserFrom = %+v, %v; want zero, false", u, ok)
	}
}

func TestSessionCookieAttributes(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/login", nil)
	rec := httptest.NewRecorder()
	auth.SetSessionCookie(rec, req, "token-value", 7*24*time.Hour)

	c, ok := sessionCookie(t, rec)
	if !ok {
		t.Fatal("no session cookie set")
	}
	if c.Name != auth.CookieName || c.Value != "token-value" {
		t.Fatalf("cookie = %s=%s", c.Name, c.Value)
	}
	if !c.HttpOnly {
		t.Fatal("cookie is not HttpOnly")
	}
	if c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("SameSite = %v, want Lax", c.SameSite)
	}
	if c.Path != "/" {
		t.Fatalf("Path = %q, want /", c.Path)
	}
	if c.MaxAge != 604800 {
		t.Fatalf("MaxAge = %d, want 604800", c.MaxAge)
	}
	if c.Secure {
		t.Fatal("plain-HTTP request must not set Secure; login would silently fail behind the tunnel")
	}
}

func TestSessionCookieSecureOnlyOnTLS(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/login", nil)
	req.TLS = &tls.ConnectionState{}
	rec := httptest.NewRecorder()
	auth.SetSessionCookie(rec, req, "token-value", time.Hour)
	c, ok := sessionCookie(t, rec)
	if !ok {
		t.Fatal("no session cookie set")
	}
	if !c.Secure {
		t.Fatal("TLS request must set Secure")
	}
}

func TestClearSessionCookieMatchesAttributes(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/logout", nil)
	rec := httptest.NewRecorder()
	auth.ClearSessionCookie(rec, req)

	c, ok := sessionCookie(t, rec)
	if !ok {
		t.Fatal("no clearing cookie set")
	}
	if c.Value != "" {
		t.Fatalf("clearing cookie value = %q, want empty", c.Value)
	}
	if c.MaxAge != -1 {
		t.Fatalf("MaxAge = %d, want -1 (Max-Age=0)", c.MaxAge)
	}
	if !c.HttpOnly || c.Path != "/" || c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("clearing cookie must keep the session cookie attributes: %+v", c)
	}
}

func sessionCookie(t *testing.T, rec *httptest.ResponseRecorder) (*http.Cookie, bool) {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.CookieName {
			return c, true
		}
	}
	return nil, false
}

func TestBearerToken(t *testing.T) {
	cases := []struct {
		header string
		want   string
	}{
		{"", ""},
		{"Bearer nb_abc", "nb_abc"},
		{"bearer nb_abc", "nb_abc"},
		{"  Bearer   nb_abc  ", "nb_abc"},
		{"Basic abc", ""},
		{"Bearer", ""},
		{"Bearernb_abc", ""},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if c.header != "" {
			r.Header.Set("Authorization", c.header)
		}
		if got := auth.BearerToken(r); got != c.want {
			t.Errorf("BearerToken(%q) = %q, want %q", c.header, got, c.want)
		}
	}
}

