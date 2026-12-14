package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"notebook/internal/auth"
	"notebook/internal/store"
)

// login posts credentials with a same-origin Origin header, like the web UI.
func login(e *testEnv, username, password string) *httptest.ResponseRecorder {
	e.T.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8087/api/login",
		strings.NewReader(fmt.Sprintf(`{"username":%q,"password":%q}`, username, password)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:8087")
	return serve(e, req)
}

func TestLoginSetsCookieAndRejectsCrossOrigin(t *testing.T) {
	e := newTestServer(t)
	e.newUser("alice", "secret", store.RoleUser)

	bad := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"username":"alice","password":"secret"}`))
	bad.Header.Set("Origin", "http://evil.example")
	rec := serve(e, bad)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d, want 403", rec.Code)
	}
	if code, _ := decodeErrorBody(t, rec); code != "forbidden_origin" {
		t.Fatalf("cross-origin code = %q, want forbidden_origin", code)
	}
	if n := countSessions(t, e.DB); n != 0 {
		t.Fatalf("cross-origin login created %d sessions", n)
	}

	rec = login(e, "alice", "secret")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("login status = %d (%s), want 204", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("204 body = %q, want empty", rec.Body.String())
	}
	c, ok := findCookie(rec, auth.CookieName)
	if !ok {
		t.Fatalf("no %q cookie in %v", auth.CookieName, rec.Header().Values("Set-Cookie"))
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
		t.Fatal("Secure must be off on plain HTTP")
	}

	me := newRequest(e, http.MethodGet, "/api/me")
	me.AddCookie(c)
	rec = serve(e, me)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/me status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var got struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Role     string `json:"role"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("/api/me body %q: %v", rec.Body.String(), err)
	}
	if got.ID != "u-alice" || got.Username != "alice" || got.Role != store.RoleUser {
		t.Fatalf("/api/me = %+v", got)
	}
}

func TestLoginFailureIsIdenticalForWrongPasswordAndUnknownUser(t *testing.T) {
	e := newTestServer(t)
	e.newUser("alice", "secret", store.RoleUser)

	wrong := login(e, "alice", "wrong-password")
	unknown := login(e, "ghost", "wrong-password")

	if wrong.Code != http.StatusUnauthorized || unknown.Code != http.StatusUnauthorized {
		t.Fatalf("statuses = %d and %d, want 401 and 401", wrong.Code, unknown.Code)
	}
	if wrong.Body.String() != unknown.Body.String() {
		t.Fatalf("bodies differ:\n wrong password: %s\nunknown user: %s", wrong.Body.String(), unknown.Body.String())
	}
	if code, msg := decodeErrorBody(t, wrong); code != "invalid_credentials" || msg == "" {
		t.Fatalf("error envelope = %q, %q", code, msg)
	}
	for name, rec := range map[string]*httptest.ResponseRecorder{"wrong password": wrong, "unknown user": unknown} {
		if _, ok := findCookie(rec, auth.CookieName); ok {
			t.Fatalf("%s: failed login set a cookie", name)
		}
	}
	if n := countSessions(t, e.DB); n != 0 {
		t.Fatalf("failed logins created %d sessions", n)
	}
}

func TestLoginRejectsDisabledUser(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "secret", store.RoleUser)
	if err := e.DB.SetUserDisabled(context.Background(), u.ID, true); err != nil {
		t.Fatal(err)
	}
	rec := login(e, "alice", "secret")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if _, ok := findCookie(rec, auth.CookieName); ok {
		t.Fatal("disabled user got a cookie")
	}
	if n := countSessions(t, e.DB); n != 0 {
		t.Fatalf("disabled user login created %d sessions", n)
	}
}

func TestLoginRejectsBadRequest(t *testing.T) {
	e := newTestServer(t)

	rec := serve(e, newRequest(e, http.MethodPost, "http://127.0.0.1:8087/api/login", "{"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed JSON status = %d, want 400", rec.Code)
	}
	if code, _ := decodeErrorBody(t, rec); code != "invalid_json" {
		t.Fatalf("malformed JSON code = %q, want invalid_json", code)
	}

	rec = serve(e, newRequest(e, http.MethodGet, "http://127.0.0.1:8087/api/login"))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); allow != http.MethodPost {
		t.Fatalf("Allow = %q, want POST", allow)
	}
}

func TestLogoutDeletesSessionAndClearsCookie(t *testing.T) {
	e := newTestServer(t)
	e.newUser("alice", "secret", store.RoleUser)

	rec := login(e, "alice", "secret")
	c, ok := findCookie(rec, auth.CookieName)
	if !ok {
		t.Fatal("login did not set a cookie")
	}
	if n := countSessions(t, e.DB); n != 1 {
		t.Fatalf("sessions after login = %d, want 1", n)
	}

	out := newRequest(e, http.MethodPost, "/api/logout")
	out.AddCookie(c)
	rec = serve(e, out)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout status = %d (%s), want 204", rec.Code, rec.Body.String())
	}
	cleared, ok := findCookie(rec, auth.CookieName)
	if !ok {
		t.Fatal("logout did not clear the cookie")
	}
	if cleared.Value != "" || cleared.MaxAge != -1 {
		t.Fatalf("clearing cookie = value %q, MaxAge %d", cleared.Value, cleared.MaxAge)
	}
	if !cleared.HttpOnly || cleared.Path != "/" || cleared.SameSite != http.SameSiteLaxMode {
		t.Fatalf("clearing cookie attributes changed: %+v", cleared)
	}
	if n := countSessions(t, e.DB); n != 0 {
		t.Fatalf("sessions after logout = %d, want 0", n)
	}

	me := newRequest(e, http.MethodGet, "/api/me")
	me.AddCookie(c)
	if rec := serve(e, me); rec.Code != http.StatusUnauthorized {
		t.Fatalf("me after logout = %d, want 401", rec.Code)
	}

	// Logout is idempotent: a stale cookie, an unknown cookie or no cookie at
	// all still clears the cookie and returns 204.
	for name, cookie := range map[string]*http.Cookie{
		"no cookie":       nil,
		"unknown cookie":  {Name: auth.CookieName, Value: "not-a-session"},
		"expired session": {Name: auth.CookieName, Value: "expired-token"},
	} {
		req := newRequest(e, http.MethodPost, "/api/logout")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := serve(e, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("%s logout = %d (%s), want 204", name, rec.Code, rec.Body.String())
		}
		cleared, ok := findCookie(rec, auth.CookieName)
		if !ok {
			t.Fatalf("%s logout did not clear the cookie", name)
		}
		if cleared.Value != "" || cleared.MaxAge != -1 {
			t.Fatalf("%s clearing cookie = value %q, MaxAge %d", name, cleared.Value, cleared.MaxAge)
		}
	}
}

func TestMeRequiresCookie(t *testing.T) {
	e := newTestServer(t)
	e.newUser("alice", "secret", store.RoleUser)

	rec := serve(e, newRequest(e, http.MethodGet, "/api/me"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if code, _ := decodeErrorBody(t, rec); code != "unauthorized" {
		t.Fatalf("code = %q, want unauthorized", code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}

	req := newRequest(e, http.MethodGet, "/api/me")
	req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: "not-a-session"})
	if rec := serve(e, req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown cookie status = %d, want 401", rec.Code)
	}
}

func TestMeExpiredSession(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "secret", store.RoleUser)
	token := "expired-token"
	now := time.Now().UTC()
	if _, err := e.DB.Exec(context.Background(),
		"INSERT INTO sessions (id, user_id, created_at, expires_at) VALUES (?, ?, ?, ?)",
		sessionID(token), u.ID,
		now.Add(-8*24*time.Hour).Format(time.RFC3339),
		now.Add(-time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatalf("insert expired session: %v", err)
	}

	req := newRequest(e, http.MethodGet, "/api/me")
	req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: token})
	rec := serve(e, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if code, _ := decodeErrorBody(t, rec); code != "unauthorized" {
		t.Fatalf("code = %q, want unauthorized", code)
	}
}

func TestMeDisabledUser(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "secret", store.RoleUser)
	c := sessionCookieFor(e, u)
	if err := e.DB.SetUserDisabled(context.Background(), u.ID, true); err != nil {
		t.Fatal(err)
	}

	req := newRequest(e, http.MethodGet, "/api/me")
	req.AddCookie(c)
	if rec := serve(e, req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestWriteRequestsRejectCrossSite(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "secret", store.RoleUser)
	c := sessionCookieFor(e, u)

	req := newRequest(e, http.MethodPost, "/api/logout")
	req.AddCookie(c)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := serve(e, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if n := countSessions(t, e.DB); n != 1 {
		t.Fatalf("cross-site logout deleted the session (%d left)", n)
	}

	// The check is mux-wide but only applies to state-changing methods: a
	// cross-site GET still works because it cannot change state.
	req = newRequest(e, http.MethodGet, "/api/me")
	req.AddCookie(c)
	req.Header.Set("Origin", "http://evil.example")
	if rec := serve(e, req); rec.Code != http.StatusOK {
		t.Fatalf("cross-site GET = %d, want 200", rec.Code)
	}
}

func TestSessionCookieIsReissuedWhenExpirySlides(t *testing.T) {
	e := newTestServer(t)
	e.newUser("alice", "secret", store.RoleUser)

	rec := login(e, "alice", "secret")
	c, ok := findCookie(rec, auth.CookieName)
	if !ok {
		t.Fatal("login did not set a cookie")
	}

	// Five days into a seven-day session: two days remain, so the next
	// authenticated request slides the server-side expiry and must also
	// refresh the browser's Max-Age, otherwise the cookie dies on day seven
	// even though the user is active.
	now := time.Now().UTC()
	e.backdateSession(c.Value, now.Add(-5*24*time.Hour), now.Add(2*24*time.Hour))

	req := newRequest(e, http.MethodGet, "/api/me")
	req.AddCookie(c)
	rec = serve(e, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/me status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	reissued, ok := findCookie(rec, auth.CookieName)
	if !ok {
		t.Fatalf("sliding request did not re-issue the cookie: %v", rec.Header().Values("Set-Cookie"))
	}
	if reissued.Value != c.Value {
		t.Fatalf("re-issued cookie value = %q, want unchanged %q", reissued.Value, c.Value)
	}
	if reissued.MaxAge != 604800 {
		t.Fatalf("re-issued MaxAge = %d, want 604800", reissued.MaxAge)
	}
	if !reissued.HttpOnly || reissued.Path != "/" || reissued.SameSite != http.SameSiteLaxMode || reissued.Secure {
		t.Fatalf("re-issued cookie attributes changed: %+v", reissued)
	}

	// The just-slid session is within the one-hour threshold, so the next
	// request must not write or re-issue anything.
	req = newRequest(e, http.MethodGet, "/api/me")
	req.AddCookie(c)
	rec = serve(e, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("second /api/me status = %d, want 200", rec.Code)
	}
	if _, ok := findCookie(rec, auth.CookieName); ok {
		t.Fatalf("steady request re-issued the cookie: %v", rec.Header().Values("Set-Cookie"))
	}
}

func TestLoginRejectsOversizedBody(t *testing.T) {
	e := newTestServer(t)
	body := `{"username":"` + strings.Repeat("a", (1<<20)+1) + `"}`
	rec := serve(e, newRequest(e, http.MethodPost, "http://127.0.0.1:8087/api/login", body))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d (%s), want 413", rec.Code, rec.Body.String())
	}
	if code, _ := decodeErrorBody(t, rec); code != "payload_too_large" {
		t.Fatalf("oversized body code = %q, want payload_too_large", code)
	}
}

func TestLoopbackLoginFailuresDoNotLockOutOtherUsers(t *testing.T) {
	e := newTestServer(t)
	e.newUser("alice", "secret", store.RoleUser)

	failFromLoopback := func(username string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8087/api/login",
			strings.NewReader(fmt.Sprintf(`{"username":%q,"password":"wrong"}`, username)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://127.0.0.1:8087")
		// Behind the ssh tunnel every peer is 127.0.0.1.
		req.RemoteAddr = "127.0.0.1:54321"
		return serve(e, req)
	}

	for i := 0; i < 10; i++ {
		if rec := failFromLoopback(fmt.Sprintf("ghost-%d", i)); rec.Code != http.StatusUnauthorized {
			t.Fatalf("loopback failure %d = %d, want 401", i+1, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8087/api/login",
		strings.NewReader(`{"username":"alice","password":"secret"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:8087")
	req.RemoteAddr = "127.0.0.1:54321"
	rec := serve(e, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("legitimate loopback login = %d (%s), want 204", rec.Code, rec.Body.String())
	}
	if _, ok := findCookie(rec, auth.CookieName); !ok {
		t.Fatal("legitimate loopback login set no cookie")
	}
}

func TestLoginRateLimitBlocksAfterFiveFailures(t *testing.T) {
	e := newTestServer(t)
	e.newUser("alice", "secret", store.RoleUser)

	for i := 0; i < 5; i++ {
		if rec := login(e, "alice", "wrong"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d = %d, want 401", i+1, rec.Code)
		}
	}
	rec := login(e, "alice", "secret")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("attempt after five failures = %d, want 429", rec.Code)
	}
	if code, _ := decodeErrorBody(t, rec); code != "too_many_attempts" {
		t.Fatalf("code = %q, want too_many_attempts", code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("429 response has no Retry-After header")
	}
	if n := countSessions(t, e.DB); n != 0 {
		t.Fatalf("blocked login created %d sessions", n)
	}
}
