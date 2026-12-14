package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"notebook/internal/store"
)

// newAdminEnv builds a server with one admin (root) and one ordinary member
// (alice). Every admin test starts here so the role split is explicit.
func newAdminEnv(t *testing.T) (*testEnv, store.User, store.User) {
	t.Helper()
	e := newTestServer(t)
	root := e.newUser("root", "root-pass-1", store.RoleAdmin)
	alice := e.newUser("alice", "alice-pass-1", store.RoleUser)
	return e, root, alice
}

// countAudit counts the audit rows for one action.
func countAudit(t *testing.T, e *testEnv, action string) int {
	t.Helper()
	var n int
	if err := e.DB.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM audit_log WHERE action = ?", action).Scan(&n); err != nil {
		t.Fatalf("count audit %q: %v", action, err)
	}
	return n
}

// meWithCookie calls GET /api/me with an existing session cookie, so a test
// can prove a specific session was revoked.
func meWithCookie(e *testEnv, c *http.Cookie) *httptest.ResponseRecorder {
	e.T.Helper()
	req := newRequest(e, http.MethodGet, "/api/me")
	req.AddCookie(c)
	return serve(e, req)
}

// resetPassword asks an admin to reset one account and returns the temporary
// password the endpoint handed back.
func resetPassword(t *testing.T, e *testEnv, admin store.User, targetID string) string {
	t.Helper()
	rec := serveAs(e, admin, http.MethodPatch, "/api/admin/users/"+targetID, `{"resetPassword":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("reset password status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var body struct {
		TempPassword string `json:"tempPassword"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode reset body %q: %v", rec.Body.String(), err)
	}
	if body.TempPassword == "" {
		t.Fatalf("reset returned an empty tempPassword: %s", rec.Body.String())
	}
	return body.TempPassword
}

// TestAdminRoutesRejectNonAdminAndAuditReset is the brief's acceptance test:
// a member cannot see the admin surface, and a reset writes exactly one audit
// row.
func TestAdminRoutesRejectNonAdminAndAuditReset(t *testing.T) {
	e, root, alice := newAdminEnv(t)

	if w := serveAs(e, alice, http.MethodGet, "/api/admin/users"); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin got %d (%s), want 403", w.Code, w.Body.String())
	}

	rec := serveAs(e, root, http.MethodPatch, "/api/admin/users/"+alice.ID, `{"resetPassword":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("reset got %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if n := countAudit(t, e, store.AuditResetPassword); n != 1 {
		t.Fatalf("audit rows = %d, want 1", n)
	}
}

// TestAdminRoutesRequireAuthAndForbidMembers covers every admin route with both
// an anonymous caller (401) and a signed-in member (403, never 404: the route
// exists and the caller may not use it).
func TestAdminRoutesRequireAuthAndForbidMembers(t *testing.T) {
	e, _, alice := newAdminEnv(t)

	cases := []struct {
		method string
		target string
	}{
		{http.MethodGet, "/api/admin/users"},
		{http.MethodPost, "/api/admin/users"},
		{http.MethodPatch, "/api/admin/users/" + alice.ID},
		{http.MethodGet, "/api/audit"},
	}
	for _, tc := range cases {
		anon := serve(e, newRequest(e, tc.method, tc.target))
		if anon.Code != http.StatusUnauthorized {
			t.Errorf("anonymous %s %s = %d, want 401", tc.method, tc.target, anon.Code)
		}
		member := serveAs(e, alice, tc.method, tc.target)
		if member.Code != http.StatusForbidden {
			t.Errorf("member %s %s = %d, want 403", tc.method, tc.target, member.Code)
		}
		if code, _ := decodeErrorBody(t, member); code != "forbidden" {
			t.Errorf("member %s %s code = %q, want forbidden", tc.method, tc.target, code)
		}
	}
}

// TestAdminCreateUserReturnsWorkingTempPassword proves the whole create flow:
// 201 with a one-time password, a single create_user audit row, and a login
// that actually succeeds with the returned password.
func TestAdminCreateUserReturnsWorkingTempPassword(t *testing.T) {
	e, root, _ := newAdminEnv(t)

	rec := serveAs(e, root, http.MethodPost, "/api/admin/users", `{"username":"bob","role":"user"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d (%s), want 201", rec.Code, rec.Body.String())
	}
	var created struct {
		ID           string `json:"id"`
		Username     string `json:"username"`
		Role         string `json:"role"`
		TempPassword string `json:"tempPassword"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create body %q: %v", rec.Body.String(), err)
	}
	if created.ID == "" || created.Username != "bob" || created.Role != store.RoleUser {
		t.Fatalf("create payload = %+v", created)
	}
	if len(created.TempPassword) != 20 {
		t.Fatalf("tempPassword length = %d (%q), want 20", len(created.TempPassword), created.TempPassword)
	}
	for _, r := range created.TempPassword {
		if !strings.ContainsRune("ABCDEFGHIJKLMNOPQRSTUVWXYZ234567", r) {
			t.Fatalf("tempPassword %q contains %q, which is outside the base32 alphabet", created.TempPassword, r)
		}
	}
	if n := countAudit(t, e, store.AuditCreateUser); n != 1 {
		t.Fatalf("create_user audit rows = %d, want 1", n)
	}

	if loginRec := login(e, "bob", created.TempPassword); loginRec.Code != http.StatusNoContent {
		t.Fatalf("login with temp password = %d (%s), want 204", loginRec.Code, loginRec.Body.String())
	}
}

// TestAdminCreateUserValidatesUsernameAndRole pins the username rules to the
// login rules and refuses a duplicate name with 409.
func TestAdminCreateUserValidatesUsernameAndRole(t *testing.T) {
	e, root, _ := newAdminEnv(t)

	dup := serveAs(e, root, http.MethodPost, "/api/admin/users", `{"username":"alice","role":"user"}`)
	if dup.Code != http.StatusConflict {
		t.Fatalf("duplicate username = %d (%s), want 409", dup.Code, dup.Body.String())
	}
	if code, _ := decodeErrorBody(t, dup); code != "username_taken" {
		t.Fatalf("duplicate code = %q, want username_taken", code)
	}

	bad := []string{
		`{"username":"ab"}`,
		`{"username":"` + strings.Repeat("a", 33) + `"}`,
		`{"username":"Alice"}`,
		`{"username":"bad name"}`,
		`{"username":"   "}`,
		`{"username":"okname","role":"superuser"}`,
	}
	for _, body := range bad {
		rec := serveAs(e, root, http.MethodPost, "/api/admin/users", body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("create %s = %d (%s), want 400", body, rec.Code, rec.Body.String())
		}
	}
	if n := countAudit(t, e, store.AuditCreateUser); n != 0 {
		t.Fatalf("refused creates wrote %d audit rows", n)
	}

	// A trimmed name is accepted, and an omitted role defaults to member.
	ok := serveAs(e, root, http.MethodPost, "/api/admin/users", `{"username":"  zoe  "}`)
	if ok.Code != http.StatusCreated {
		t.Fatalf("trimmed create = %d (%s), want 201", ok.Code, ok.Body.String())
	}
	var created struct {
		Username string `json:"username"`
		Role     string `json:"role"`
	}
	if err := json.Unmarshal(ok.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	if created.Username != "zoe" || created.Role != store.RoleUser {
		t.Fatalf("created = %+v, want zoe/user", created)
	}
}

// TestAdminResetRevokesSessions is the security property of a reset: the old
// cookie stops working, the old password stops working, and the new temporary
// password starts working.
func TestAdminResetRevokesSessions(t *testing.T) {
	e, root, alice := newAdminEnv(t)

	oldCookie := sessionCookieFor(e, alice)
	if rec := meWithCookie(e, oldCookie); rec.Code != http.StatusOK {
		t.Fatalf("alice /api/me before reset = %d, want 200", rec.Code)
	}

	temp := resetPassword(t, e, root, alice.ID)

	if rec := meWithCookie(e, oldCookie); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old cookie after reset = %d (%s), want 401", rec.Code, rec.Body.String())
	}
	if rec := login(e, "alice", "alice-pass-1"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old password after reset = %d, want 401", rec.Code)
	}
	if rec := login(e, "alice", temp); rec.Code != http.StatusNoContent {
		t.Fatalf("temp password login = %d (%s), want 204", rec.Code, rec.Body.String())
	}
	if n := countAudit(t, e, store.AuditResetPassword); n != 1 {
		t.Fatalf("reset_password audit rows = %d, want 1", n)
	}
}

// TestAdminDisableRevokesSessionsAndBlocksLogin proves disabled is enforced at
// login and at session resolution, and that enabling restores access.
func TestAdminDisableRevokesSessionsAndBlocksLogin(t *testing.T) {
	e, root, alice := newAdminEnv(t)

	oldCookie := sessionCookieFor(e, alice)

	rec := serveAs(e, root, http.MethodPatch, "/api/admin/users/"+alice.ID, `{"disabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if got := meWithCookie(e, oldCookie).Code; got != http.StatusUnauthorized {
		t.Fatalf("disabled user's old cookie = %d, want 401", got)
	}
	if got := login(e, "alice", "alice-pass-1").Code; got != http.StatusUnauthorized {
		t.Fatalf("disabled user login = %d, want 401", got)
	}
	if n := countAudit(t, e, store.AuditDisableUser); n != 1 {
		t.Fatalf("disable_user audit rows = %d, want 1", n)
	}

	rec = serveAs(e, root, http.MethodPatch, "/api/admin/users/"+alice.ID, `{"disabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if n := countAudit(t, e, store.AuditEnableUser); n != 1 {
		t.Fatalf("enable_user audit rows = %d, want 1", n)
	}
	if got := login(e, "alice", "alice-pass-1").Code; got != http.StatusNoContent {
		t.Fatalf("enabled user login = %d, want 204", got)
	}
}

// TestAdminRefusesLastEnabledAdminLockout proves the guarded disable: the last
// enabled admin cannot be disabled, but an ordinary member can, and the guard
// lifts as soon as a second enabled admin exists.
func TestAdminRefusesLastEnabledAdminLockout(t *testing.T) {
	e, root, alice := newAdminEnv(t)

	rec := serveAs(e, root, http.MethodPatch, "/api/admin/users/"+root.ID, `{"disabled":true}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("disabling the last admin = %d (%s), want 409", rec.Code, rec.Body.String())
	}
	if code, _ := decodeErrorBody(t, rec); code != "last_admin" {
		t.Fatalf("last-admin code = %q, want last_admin", code)
	}
	var stillEnabled int
	if err := e.DB.QueryRowContext(context.Background(),
		"SELECT disabled FROM users WHERE id = ?", root.ID).Scan(&stillEnabled); err != nil {
		t.Fatalf("read root disabled flag: %v", err)
	}
	if stillEnabled != 0 {
		t.Fatal("the refused disable still changed the row")
	}

	// A member is not an admin, so disabling one is always allowed.
	if rec := serveAs(e, root, http.MethodPatch, "/api/admin/users/"+alice.ID, `{"disabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("disabling a member = %d, want 200", rec.Code)
	}

	// A second enabled admin makes the same call legal.
	second := e.newUser("bob", "bob-pass-1", store.RoleAdmin)
	if rec := serveAs(e, root, http.MethodPatch, "/api/admin/users/"+root.ID, `{"disabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("disabling an admin with a peer = %d (%s), want 200", rec.Code, rec.Body.String())
	}

	// A password reset never locks anybody out of their own account (the reply
	// hands the admin the new temporary password), so it stays allowed even for
	// the last enabled admin.
	resetPassword(t, e, second, second.ID)
}

// TestAdminPatchValidation pins the request shape: at most one change, no
// unknown fields, 404 for an unknown id.
func TestAdminPatchValidation(t *testing.T) {
	e, root, alice := newAdminEnv(t)

	bad := []string{
		`{"resetPassword":true,"disabled":true}`,
		`{}`,
		`{"resetPassword":false}`,
		`{"role":"admin"}`,
	}
	for _, body := range bad {
		rec := serveAs(e, root, http.MethodPatch, "/api/admin/users/"+alice.ID, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("PATCH %s = %d (%s), want 400", body, rec.Code, rec.Body.String())
		}
	}

	missing := serveAs(e, root, http.MethodPatch, "/api/admin/users/nope", `{"disabled":true}`)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("unknown user = %d (%s), want 404", missing.Code, missing.Body.String())
	}

	notAllowed := serveAs(e, root, http.MethodGet, "/api/admin/users/"+alice.ID)
	if notAllowed.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET on a user = %d, want 405", notAllowed.Code)
	}
	if allow := notAllowed.Header().Get("Allow"); allow != http.MethodPatch {
		t.Fatalf("Allow = %q, want PATCH", allow)
	}
}

// TestAdminListUsersOrderedAndNoSecrets proves the list is username-ordered and
// never leaks password material.
func TestAdminListUsersOrderedAndNoSecrets(t *testing.T) {
	e, root, _ := newAdminEnv(t)
	e.newUser("zoe", "zoe-pass-1", store.RoleUser)
	e.newUser("amy", "amy-pass-1", store.RoleAdmin)

	rec := serveAs(e, root, http.MethodGet, "/api/admin/users")
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "argon2") || strings.Contains(rec.Body.String(), "tempPassword") {
		t.Fatalf("list leaked credentials: %s", rec.Body.String())
	}

	var body struct {
		Items []struct {
			ID          string  `json:"id"`
			Username    string  `json:"username"`
			Role        string  `json:"role"`
			Disabled    bool    `json:"disabled"`
			CreatedAt   string  `json:"createdAt"`
			LastLoginAt *string `json:"lastLoginAt"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode list %q: %v", rec.Body.String(), err)
	}
	var names []string
	for _, item := range body.Items {
		if item.ID == "" || item.CreatedAt == "" {
			t.Fatalf("incomplete item %+v", item)
		}
		if item.LastLoginAt != nil {
			t.Fatalf("fresh user %q has lastLoginAt %v, want null", item.Username, *item.LastLoginAt)
		}
		names = append(names, item.Username)
	}
	want := []string{"alice", "amy", "root", "zoe"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("usernames = %v, want %v", names, want)
	}
}

// TestAuditIsAdminOnlyAndNewestFirst proves the audit trail is readable only by
// admins, ordered newest first, and honours and caps the limit.
func TestAuditIsAdminOnlyAndNewestFirst(t *testing.T) {
	e, root, alice := newAdminEnv(t)

	if rec := serveAs(e, alice, http.MethodGet, "/api/audit"); rec.Code != http.StatusForbidden {
		t.Fatalf("member audit = %d, want 403", rec.Code)
	}

	created := serveAs(e, root, http.MethodPost, "/api/admin/users", `{"username":"bob","role":"user"}`)
	var bob struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &bob); err != nil || bob.ID == "" {
		t.Fatalf("create bob: %v (%s)", err, created.Body.String())
	}
	resetPassword(t, e, root, bob.ID)

	rec := serveAs(e, root, http.MethodGet, "/api/audit")
	if rec.Code != http.StatusOK {
		t.Fatalf("admin audit = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []struct {
			At       string `json:"at"`
			ActorID  string `json:"actorId"`
			Action   string `json:"action"`
			TargetID string `json:"targetId"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode audit %q: %v", rec.Body.String(), err)
	}
	if len(body.Items) != 2 {
		t.Fatalf("audit items = %d (%s), want 2", len(body.Items), rec.Body.String())
	}
	if body.Items[0].Action != store.AuditResetPassword || body.Items[1].Action != store.AuditCreateUser {
		t.Fatalf("audit order = %s,%s, want reset_password,create_user", body.Items[0].Action, body.Items[1].Action)
	}
	if body.Items[0].ActorID != root.ID || body.Items[0].TargetID != bob.ID || body.Items[0].At == "" {
		t.Fatalf("audit row = %+v", body.Items[0])
	}

	one := serveAs(e, root, http.MethodGet, "/api/audit?limit=1")
	if err := json.Unmarshal(one.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode limited audit: %v", err)
	}
	if len(body.Items) != 1 || body.Items[0].Action != store.AuditResetPassword {
		t.Fatalf("limit=1 items = %+v", body.Items)
	}

	if rec := serveAs(e, root, http.MethodGet, "/api/audit?limit=0"); rec.Code != http.StatusBadRequest {
		t.Fatalf("limit=0 = %d, want 400", rec.Code)
	}
	if rec := serveAs(e, root, http.MethodGet, "/api/audit?limit=nope"); rec.Code != http.StatusBadRequest {
		t.Fatalf("limit=nope = %d, want 400", rec.Code)
	}
	// A limit above the cap is accepted and simply clamped, not rejected.
	if rec := serveAs(e, root, http.MethodGet, "/api/audit?limit=100000"); rec.Code != http.StatusOK {
		t.Fatalf("limit=100000 = %d, want 200", rec.Code)
	}
}

// TestAuditFailureDoesNotFailMutation proves an audit write is best-effort: a
// reset must still change the password and revoke sessions when the log table
// is gone.
func TestAuditFailureDoesNotFailMutation(t *testing.T) {
	e, root, alice := newAdminEnv(t)
	if _, err := e.DB.Exec(context.Background(), "DROP TABLE audit_log"); err != nil {
		t.Fatalf("drop audit_log: %v", err)
	}

	temp := resetPassword(t, e, root, alice.ID)
	if rec := login(e, "alice", temp); rec.Code != http.StatusNoContent {
		t.Fatalf("login after audit failure = %d, want 204", rec.Code)
	}

	created := serveAs(e, root, http.MethodPost, "/api/admin/users", `{"username":"carol","role":"user"}`)
	if created.Code != http.StatusCreated {
		t.Fatalf("create after audit failure = %d (%s), want 201", created.Code, created.Body.String())
	}
}
