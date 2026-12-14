package httpapi_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"notebook/internal/store"
)

// userHash reads the stored password hash so a rejected change can prove it
// wrote nothing.
func userHash(t *testing.T, e *testEnv, id string) string {
	t.Helper()
	var hash string
	if err := e.DB.QueryRowContext(context.Background(),
		"SELECT pass_hash FROM users WHERE id = ?", id).Scan(&hash); err != nil {
		t.Fatalf("read hash of %q: %v", id, err)
	}
	return hash
}

// serveWithCookie is serveAs without minting a fresh session: the caller passes
// a specific cookie so a test can prove which sessions survived a change.
func serveWithCookie(e *testEnv, c *http.Cookie, method, target string, body ...string) *httptest.ResponseRecorder {
	e.T.Helper()
	req := newRequest(e, method, target, body...)
	req.AddCookie(c)
	return serve(e, req)
}

// postAccountForm submits the no-JS fallback form the way a browser without
// JavaScript would.
func postAccountForm(e *testEnv, c *http.Cookie, current, next, repeat string) *httptest.ResponseRecorder {
	e.T.Helper()
	form := url.Values{
		"currentPassword": {current},
		"newPassword":     {next},
		"repeatPassword":  {repeat},
	}
	req := httptest.NewRequest(http.MethodPost, "/account", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if c != nil {
		req.AddCookie(c)
	}
	return serve(e, req)
}

// newestAudit returns the actor and target of the newest row for one action.
func newestAudit(t *testing.T, e *testEnv, action string) (actorID, targetID string) {
	t.Helper()
	if err := e.DB.QueryRowContext(context.Background(),
		"SELECT actor_id, target_id FROM audit_log WHERE action = ? ORDER BY at DESC, rowid DESC LIMIT 1",
		action).Scan(&actorID, &targetID); err != nil {
		t.Fatalf("read newest audit %q: %v", action, err)
	}
	return actorID, targetID
}

// TestAPIPasswordWrongCurrentIsForbiddenAndWritesNothing covers the ruling that
// a wrong current password is 403, not 401: the caller is authenticated, the
// supplied secret is not.
func TestAPIPasswordWrongCurrentIsForbiddenAndWritesNothing(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "alice-pass-1", store.RoleUser)
	current := sessionCookieFor(e, alice)
	other := sessionCookieFor(e, alice)
	before := userHash(t, e, alice.ID)

	rec := serveWithCookie(e, current, http.MethodPost, "/api/password",
		`{"currentPassword":"wrong-pass-1","newPassword":"brand-new-pass"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong current password = %d (%s), want 403", rec.Code, rec.Body.String())
	}
	if _, message := decodeErrorBody(t, rec); message != "wrong password" {
		t.Fatalf("wrong current password message = %q, want %q", message, "wrong password")
	}
	if got := userHash(t, e, alice.ID); got != before {
		t.Fatal("wrong current password changed the stored hash")
	}
	if n := countAudit(t, e, "change_password"); n != 0 {
		t.Fatalf("wrong current password wrote %d change_password audit rows, want 0", n)
	}
	if rec := meWithCookie(e, current); rec.Code != http.StatusOK {
		t.Fatalf("current session after a rejected change = %d, want 200", rec.Code)
	}
	if rec := meWithCookie(e, other); rec.Code != http.StatusOK {
		t.Fatalf("other session after a rejected change = %d, want 200", rec.Code)
	}
}

// TestAPIPasswordRejectsInvalidNewPassword covers the new-password rules: at
// least ten runes (not bytes), a different secret, and account.ValidatePassword.
func TestAPIPasswordRejectsInvalidNewPassword(t *testing.T) {
	cases := []struct {
		name    string
		next    string
		wantSub string
	}{
		{"nine ASCII runes", "short-123", "10"},
		{"nine multi-byte runes", "密码密码密码密码密", "10"},
		{"empty", "", "10"},
		{"same as current", "alice-pass-1", "current"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestServer(t)
			alice := e.newUser("alice", "alice-pass-1", store.RoleUser)
			cookie := sessionCookieFor(e, alice)
			before := userHash(t, e, alice.ID)

			body := fmt.Sprintf(`{"currentPassword":%q,"newPassword":%q}`, "alice-pass-1", tc.next)
			rec := serveWithCookie(e, cookie, http.MethodPost, "/api/password", body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("new password %q = %d (%s), want 400", tc.next, rec.Code, rec.Body.String())
			}
			if _, message := decodeErrorBody(t, rec); !strings.Contains(message, tc.wantSub) {
				t.Fatalf("message = %q, want it to contain %q", message, tc.wantSub)
			}
			if got := userHash(t, e, alice.ID); got != before {
				t.Fatalf("rejected new password %q changed the stored hash", tc.next)
			}
			if n := countAudit(t, e, "change_password"); n != 0 {
				t.Fatalf("rejected new password wrote %d audit rows, want 0", n)
			}
		})
	}
}

// TestAPIPasswordChangeKeepsCallerAndRevokesOtherSessions covers the session
// semantics: the cookie that asked for the change survives, every other session
// of that user is deleted, and exactly one self-targeted audit row is written.
func TestAPIPasswordChangeKeepsCallerAndRevokesOtherSessions(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "alice-pass-1", store.RoleUser)
	current := sessionCookieFor(e, alice)
	other := sessionCookieFor(e, alice)
	if n := countUserSessions(t, e, alice.ID); n != 2 {
		t.Fatalf("setup sessions = %d, want 2", n)
	}

	body := `{"currentPassword":"alice-pass-1","newPassword":"new-password-1"}`
	rec := serveWithCookie(e, current, http.MethodPost, "/api/password", body)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("change password = %d (%s), want 204", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("204 body = %q, want empty", rec.Body.String())
	}
	if n := countUserSessions(t, e, alice.ID); n != 1 {
		t.Fatalf("sessions after change = %d, want only the caller", n)
	}
	if rec := meWithCookie(e, current); rec.Code != http.StatusOK {
		t.Fatalf("caller session after change = %d, want 200", rec.Code)
	}
	if rec := meWithCookie(e, other); rec.Code != http.StatusUnauthorized {
		t.Fatalf("other session after change = %d, want 401", rec.Code)
	}

	if n := countAudit(t, e, "change_password"); n != 1 {
		t.Fatalf("change_password audit rows = %d, want exactly 1", n)
	}
	actor, target := newestAudit(t, e, "change_password")
	if actor != alice.ID || target != alice.ID {
		t.Fatalf("audit actor/target = %q/%q, want %q/%q", actor, target, alice.ID, alice.ID)
	}

	if rec := login(e, "alice", "new-password-1"); rec.Code != http.StatusNoContent {
		t.Fatalf("login with new password = %d (%s), want 204", rec.Code, rec.Body.String())
	}
	if rec := login(e, "alice", "alice-pass-1"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("login with old password = %d (%s), want 401", rec.Code, rec.Body.String())
	}
}

// TestAccountPageShowsResetNoticeOnlyForTargetUser proves the page reports the
// last admin reset from audit_log, not from a guess, and only for the account it
// targeted.
func TestAccountPageShowsResetNoticeOnlyForTargetUser(t *testing.T) {
	e, root, alice := newAdminEnv(t)
	cookie := sessionCookieFor(e, alice)

	before := serveWithCookie(e, cookie, http.MethodGet, "/account")
	if before.Code != http.StatusOK {
		t.Fatalf("GET /account = %d (%s), want 200", before.Code, before.Body.String())
	}
	page := before.Body.String()
	for _, want := range []string{alice.Username, `action="/account"`, `name="currentPassword"`, `name="newPassword"`, `name="repeatPassword"`, `href="/account"`} {
		if !strings.Contains(page, want) {
			t.Fatalf("account page missing %q:\n%s", want, page)
		}
	}
	if strings.Contains(page, "上次管理员重置你的密码") {
		t.Fatal("account page shows a reset notice before any reset audit row exists")
	}
	if strings.Contains(page, "<script") {
		t.Fatal("account page must work without JavaScript but ships a script tag")
	}

	resetPassword(t, e, root, alice.ID)

	// The reset revoked alice's sessions, so the notice is read with a new one.
	after := serveWithCookie(e, sessionCookieFor(e, alice), http.MethodGet, "/account")
	if after.Code != http.StatusOK {
		t.Fatalf("GET /account after reset = %d (%s), want 200", after.Code, after.Body.String())
	}
	body := after.Body.String()
	if !strings.Contains(body, "上次管理员重置你的密码：") {
		t.Fatalf("account page missing the reset notice after an admin reset:\n%s", body)
	}
	if !regexp.MustCompile(`\d{4}-\d{2}-\d{2} \d{2}:\d{2}`).MatchString(body) {
		t.Fatalf("reset notice has no local timestamp:\n%s", body)
	}

	bob := e.newUser("bob", "bob-pass-12", store.RoleUser)
	bobPage := serveWithCookie(e, sessionCookieFor(e, bob), http.MethodGet, "/account")
	if strings.Contains(bobPage.Body.String(), "上次管理员重置你的密码") {
		t.Fatalf("bob's account page shows alice's reset notice:\n%s", bobPage.Body.String())
	}
}

// TestAccountFormChangesPasswordWithoutJS proves the progressive-enhancement
// path: a plain form POST changes the password, keeps the caller, revokes other
// sessions, audits once, and redirects to the success state.
func TestAccountFormChangesPasswordWithoutJS(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "alice-pass-1", store.RoleUser)
	current := sessionCookieFor(e, alice)
	other := sessionCookieFor(e, alice)

	// Ten runes in three-byte characters: the limit is runes, not bytes.
	const newPassword = "密码密码密码密码密码"
	rec := postAccountForm(e, current, "alice-pass-1", newPassword, newPassword)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("form change = %d (%s), want 303", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/account?ok=1" {
		t.Fatalf("form redirect = %q, want /account?ok=1", loc)
	}
	if rec := meWithCookie(e, current); rec.Code != http.StatusOK {
		t.Fatalf("caller session after form change = %d, want 200", rec.Code)
	}
	if rec := meWithCookie(e, other); rec.Code != http.StatusUnauthorized {
		t.Fatalf("other session after form change = %d, want 401", rec.Code)
	}
	if n := countUserSessions(t, e, alice.ID); n != 1 {
		t.Fatalf("sessions after form change = %d, want 1", n)
	}
	if n := countAudit(t, e, "change_password"); n != 1 {
		t.Fatalf("change_password audit rows = %d, want 1", n)
	}
	if actor, target := newestAudit(t, e, "change_password"); actor != alice.ID || target != alice.ID {
		t.Fatalf("audit actor/target = %q/%q, want self", actor, target)
	}

	if rec := login(e, "alice", newPassword); rec.Code != http.StatusNoContent {
		t.Fatalf("login with new password = %d (%s), want 204", rec.Code, rec.Body.String())
	}
	if rec := login(e, "alice", "alice-pass-1"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("login with old password = %d (%s), want 401", rec.Code, rec.Body.String())
	}

	okPage := serveWithCookie(e, current, http.MethodGet, "/account?ok=1")
	if okPage.Code != http.StatusOK || !strings.Contains(okPage.Body.String(), "密码已更新") {
		t.Fatalf("GET /account?ok=1 = %d, want the success state:\n%s", okPage.Code, okPage.Body.String())
	}
}

// TestAccountFormRejectsInvalidInput covers the inline-error path of the no-JS
// form: wrong current is forbidden, bad new passwords are 400, and none of them
// writes a hash or an audit row.
func TestAccountFormRejectsInvalidInput(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "alice-pass-1", store.RoleUser)
	cookie := sessionCookieFor(e, alice)
	before := userHash(t, e, alice.ID)

	checks := []struct {
		name                 string
		current, next, again string
		wantStatus           int
		wantSub              string
	}{
		{"wrong current", "not-the-password", "new-password-1", "new-password-1", http.StatusForbidden, "wrong password"},
		{"too short", "alice-pass-1", "short-123", "short-123", http.StatusBadRequest, "10"},
		{"same as current", "alice-pass-1", "alice-pass-1", "alice-pass-1", http.StatusBadRequest, "相同"},
		{"repeat mismatch", "alice-pass-1", "new-password-1", "new-password-2", http.StatusBadRequest, "两次"},
	}
	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			rec := postAccountForm(e, cookie, tc.current, tc.next, tc.again)
			if rec.Code != tc.wantStatus {
				t.Fatalf("form %s = %d (%s), want %d", tc.name, rec.Code, rec.Body.String(), tc.wantStatus)
			}
			if !strings.Contains(rec.Body.String(), tc.wantSub) {
				t.Fatalf("form %s body missing %q:\n%s", tc.name, tc.wantSub, rec.Body.String())
			}
			if got := userHash(t, e, alice.ID); got != before {
				t.Fatalf("form %s changed the stored hash", tc.name)
			}
			if n := countAudit(t, e, "change_password"); n != 0 {
				t.Fatalf("form %s wrote %d audit rows, want 0", tc.name, n)
			}
		})
	}
}

// TestAccountRequiresLogin covers both write surfaces: an anonymous API call and
// an anonymous form submission must be refused with 401. The page itself keeps
// the app-wide 303 to the login form.
func TestAccountRequiresLogin(t *testing.T) {
	e := newTestServer(t)

	page := serve(e, newRequest(e, http.MethodGet, "/account"))
	if page.Code != http.StatusSeeOther || page.Header().Get("Location") != "/login?next=%2Faccount" {
		t.Fatalf("anonymous GET /account = %d %q, want 303 /login?next=%%2Faccount",
			page.Code, page.Header().Get("Location"))
	}

	api := serve(e, newRequest(e, http.MethodPost, "/api/password",
		`{"currentPassword":"whatever","newPassword":"whatever-pass"}`))
	if api.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous POST /api/password = %d (%s), want 401", api.Code, api.Body.String())
	}
	if code, _ := decodeErrorBody(t, api); code != "unauthorized" {
		t.Fatalf("anonymous API code = %q, want unauthorized", code)
	}

	form := postAccountForm(e, nil, "whatever", "whatever-pass", "whatever-pass")
	if form.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous POST /account = %d (%s), want 401", form.Code, form.Body.String())
	}
}
