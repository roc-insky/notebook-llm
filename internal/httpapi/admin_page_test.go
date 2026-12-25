package httpapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"notebook/internal/store"
)

// tempPasswordRE matches the one-time password as the admin page shows it.
var tempPasswordRE = regexp.MustCompile("<code>([A-Z2-7]{20})</code>")

// postPageForm submits a no-JS form the way a browser would: urlencoded body,
// no Origin header (same-origin form posts are allowed without one).
func postPageForm(e *testEnv, u *store.User, target string, form url.Values) *httptest.ResponseRecorder {
	e.T.Helper()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if u != nil {
		req.AddCookie(sessionCookieFor(e, *u))
	}
	return serve(e, req)
}

// tempPasswordFrom pulls the one-time password out of a rendered admin page.
func tempPasswordFrom(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	m := tempPasswordRE.FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatalf("page has no temp password: %s", rec.Body.String())
	}
	return m[1]
}

func TestAdminPageRefusesNonAdmin(t *testing.T) {
	e := newTestServer(t)
	e.newUser("admin", "admin-password-1", store.RoleAdmin)
	member := e.newUser("member", "member-password-1", store.RoleUser)

	// The page answers like a missing page, exactly as the JSON API answers 404.
	rec := serveAs(e, member, http.MethodGet, "/admin/users")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /admin/users as member: status = %d, want 404", rec.Code)
	}

	rec = postPageForm(e, &member, "/admin/users", url.Values{"username": {"eve"}, "role": {"user"}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST /admin/users as member: status = %d, want 404", rec.Code)
	}
	users, err := e.DB.ListUsers(context.Background())
	if err != nil {
		t.Fatalf("ListUsers: %v", err)
	}
	for _, u := range users {
		if u.Username == "eve" {
			t.Fatalf("a member created an account")
		}
	}
}

func TestAdminPageCreatesUserWithVisibleTempPassword(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)

	rec := postPageForm(e, &admin, "/admin/users", url.Values{"username": {"alice"}, "role": {"user"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); !strings.Contains(got, "no-store") {
		t.Fatalf("Cache-Control = %q, want no-store (the body carries a password)", got)
	}
	if !strings.Contains(rec.Body.String(), "已创建账号 alice") {
		t.Fatalf("page does not name the new account")
	}
	password := tempPasswordFrom(t, rec)

	// The shown password is the password that works.
	if rec := login(e, "alice", password); rec.Code != http.StatusNoContent {
		t.Fatalf("login with the temp password: status = %d, want 204", rec.Code)
	}

	// The account really exists with the requested role, and the creation was
	// audited.
	users, err := e.DB.ListUsers(context.Background())
	if err != nil {
		t.Fatalf("ListUsers: %v", err)
	}
	var alice *store.User
	for i := range users {
		if users[i].Username == "alice" {
			alice = &users[i]
		}
	}
	if alice == nil {
		t.Fatalf("alice was not created")
	}
	if alice.Role != store.RoleUser {
		t.Fatalf("role = %q, want %q", alice.Role, store.RoleUser)
	}
	var n int
	if err := e.DB.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM audit_log WHERE action = $1 AND target_id = $2",
		store.AuditCreateUser, alice.ID).Scan(&n); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if n != 1 {
		t.Fatalf("create_user audit rows = %d, want 1", n)
	}
}

func TestAdminPageCreateRejectsBadInput(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	e.newUser("taken", "taken-password-1", store.RoleUser)

	cases := []struct {
		name string
		form url.Values
		want int
		text string
	}{
		{"short name", url.Values{"username": {"ab"}, "role": {"user"}}, http.StatusBadRequest, "3–32"},
		{"bad characters", url.Values{"username": {"Alice!"}, "role": {"user"}}, http.StatusBadRequest, "只能用"},
		{"bad role", url.Values{"username": {"carol"}, "role": {"root"}}, http.StatusBadRequest, "角色"},
		{"taken", url.Values{"username": {"taken"}, "role": {"user"}}, http.StatusConflict, "已经有人用了"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := postPageForm(e, &admin, "/admin/users", tc.form)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.text) {
				t.Fatalf("page does not say %q", tc.text)
			}
		})
	}
}

func TestAdminPageResetHandsOutWorkingPassword(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	alice := e.newUser("alice", "old-password-1", store.RoleUser)
	// A session that must die with the old password.
	e.session(alice)

	rec := postPageForm(e, &admin, "/admin/users/"+alice.ID+"/reset", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "已重置 alice 的密码") {
		t.Fatalf("page does not name the reset account")
	}
	password := tempPasswordFrom(t, rec)

	if rec := login(e, "alice", "old-password-1"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old password still works: status = %d", rec.Code)
	}
	if rec := login(e, "alice", password); rec.Code != http.StatusNoContent {
		t.Fatalf("new password: status = %d, want 204", rec.Code)
	}

	var live int
	if err := e.DB.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM sessions WHERE user_id = $1", alice.ID).Scan(&live); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	// login() just created one, so exactly that one remains.
	if live != 1 {
		t.Fatalf("sessions after reset = %d, want 1 (the fresh login)", live)
	}
}

func TestAdminPageToggleDisablesAndEnables(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	alice := e.newUser("alice", "alice-password-1", store.RoleUser)
	aliceToken := e.session(alice)

	rec := postPageForm(e, &admin, "/admin/users/"+alice.ID+"/toggle", nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("disable: status = %d, want 303: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Location"); got != "/admin/users?done=disabled" {
		t.Fatalf("disable: Location = %q", got)
	}
	updated, err := e.DB.UserByID(context.Background(), alice.ID)
	if err != nil {
		t.Fatalf("UserByID: %v", err)
	}
	if !updated.Disabled {
		t.Fatalf("alice is still enabled")
	}
	// The session row is gone, so the cookie stops working immediately.
	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	req.AddCookie(&http.Cookie{Name: "sid", Value: aliceToken})
	if rec := serve(e, req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled user's cookie: status = %d, want 401", rec.Code)
	}

	// The flash the redirect lands on explains what happened.
	rec = serveAs(e, admin, http.MethodGet, "/admin/users?done=disabled")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "账号已停用") {
		t.Fatalf("flash missing: status = %d", rec.Code)
	}

	// Toggling again re-enables the account.
	rec = postPageForm(e, &admin, "/admin/users/"+alice.ID+"/toggle", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/users?done=enabled" {
		t.Fatalf("enable: status = %d, Location = %q", rec.Code, rec.Header().Get("Location"))
	}
	updated, err = e.DB.UserByID(context.Background(), alice.ID)
	if err != nil {
		t.Fatalf("UserByID: %v", err)
	}
	if updated.Disabled {
		t.Fatalf("alice is still disabled")
	}
	if rec := login(e, "alice", "alice-password-1"); rec.Code != http.StatusNoContent {
		t.Fatalf("re-enabled login: status = %d, want 204", rec.Code)
	}
}

func TestAdminPageRefusesSelfDisable(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	e.newUser("bob", "bob-password-1", store.RoleAdmin)

	rec := postPageForm(e, &admin, "/admin/users/"+admin.ID+"/toggle", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "不能停用自己") {
		t.Fatalf("page does not explain the refusal")
	}
	still, err := e.DB.UserByID(context.Background(), admin.ID)
	if err != nil {
		t.Fatalf("UserByID: %v", err)
	}
	if still.Disabled {
		t.Fatalf("the admin disabled themselves")
	}
}

func TestAdminPageUnknownUser(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)

	for _, target := range []string{"/admin/users/u-nope/reset", "/admin/users/u-nope/toggle"} {
		rec := postPageForm(e, &admin, target, nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("POST %s: status = %d, want 404", target, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "没有这个账号") {
			t.Fatalf("POST %s: page does not explain the 404", target)
		}
	}
}
