package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"notebook/internal/store"
)

// createAPIToken issues a token through the API, as a script would with a
// session cookie.
func createAPIToken(t *testing.T, e *testEnv, u store.User, name string) (id, raw string) {
	t.Helper()
	rec := serveAs(e, u, http.MethodPost, "/api/tokens", `{"name":"`+name+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/tokens = %d, body %s", rec.Code, rec.Body.String())
	}
	var body struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if body.ID == "" || !strings.HasPrefix(body.Token, store.APITokenPrefix) {
		t.Fatalf("create response = %+v, want id and nb_ token", body)
	}
	return body.ID, body.Token
}

func TestAPITokenCreateUseAndRevoke(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "correct horse battery", store.RoleUser)
	id, raw := createAPIToken(t, e, u, "daily")

	// The token authenticates as its owner without any cookie.
	req := newRequest(e, http.MethodGet, "/api/me")
	req.Header.Set("Authorization", "Bearer "+raw)
	rec := serve(e, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/me with token = %d, body %s", rec.Code, rec.Body.String())
	}
	var me struct {
		Username string `json:"username"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatalf("decode /api/me: %v", err)
	}
	if me.Username != "alice" {
		t.Fatalf("/api/me username = %q, want alice", me.Username)
	}

	// The list shows metadata but never the secret.
	rec = serveAs(e, u, http.MethodGet, "/api/tokens")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/tokens = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), raw) || strings.Contains(rec.Body.String(), "token_hash") {
		t.Fatalf("GET /api/tokens leaked the secret or its hash: %s", rec.Body.String())
	}

	// Revocation takes effect immediately.
	if rec := serveAs(e, u, http.MethodDelete, "/api/tokens/"+id); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/tokens/{id} = %d, body %s", rec.Code, rec.Body.String())
	}
	req = newRequest(e, http.MethodGet, "/api/me")
	req.Header.Set("Authorization", "Bearer "+raw)
	if rec := serve(e, req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token = %d, want 401", rec.Code)
	}
}

func TestAPITokenRejectsBadCredentials(t *testing.T) {
	e := newTestServer(t)
	e.newUser("alice", "correct horse battery", store.RoleUser)

	cases := []string{"", "Bearer ", "Bearer nb_not-a-real-token", "Basic abc"}
	for _, header := range cases {
		req := newRequest(e, http.MethodGet, "/api/me")
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := serve(e, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("Authorization %q = %d, want 401", header, rec.Code)
		}
	}
}

func TestAPITokenIsRejectedWhenUserIsDisabled(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "correct horse battery", store.RoleUser)
	_, raw := createAPIToken(t, e, u, "daily")

	if err := e.DB.SetUserDisabled(context.Background(), u.ID, true); err != nil {
		t.Fatalf("SetUserDisabled: %v", err)
	}
	req := newRequest(e, http.MethodGet, "/api/me")
	req.Header.Set("Authorization", "Bearer "+raw)
	if rec := serve(e, req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled user's token = %d, want 401", rec.Code)
	}
}

func TestAPITokenCreateValidatesName(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "correct horse battery", store.RoleUser)
	for _, body := range []string{`{}`, `{"name":"  "}`, `{"name":"` + strings.Repeat("x", 81) + `"}`, `{"name":"ok","extra":1}`} {
		rec := serveAs(e, u, http.MethodPost, "/api/tokens", body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST /api/tokens %s = %d, want 400", body, rec.Code)
		}
	}
}

func TestAccountTokenFormCreatesAndRevokes(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "correct horse battery", store.RoleUser)

	form := url.Values{"name": {"cli"}}
	req := newRequest(e, http.MethodPost, "/account/tokens", form.Encode())
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookieFor(e, u))
	rec := serve(e, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /account/tokens = %d, body %s", rec.Code, rec.Body.String())
	}
	match := regexp.MustCompile(`nb_[A-Za-z0-9_-]+`).FindString(rec.Body.String())
	if match == "" {
		t.Fatalf("page did not show the new token: %s", rec.Body.String())
	}

	// The page lists the token by name and prefix.
	req = newRequest(e, http.MethodGet, "/account")
	req.AddCookie(sessionCookieFor(e, u))
	rec = serve(e, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cli") {
		t.Fatalf("GET /account missing the token list: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), match) {
		t.Fatal("GET /account re-displayed the raw token")
	}

	tokens, err := e.DB.ListAPITokens(context.Background(), u.ID)
	if err != nil || len(tokens) != 1 {
		t.Fatalf("ListAPITokens = %+v, %v; want one token", tokens, err)
	}

	req = newRequest(e, http.MethodPost, "/account/tokens/"+tokens[0].ID+"/revoke")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookieFor(e, u))
	rec = serve(e, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST revoke = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/account?revoked=1" {
		t.Fatalf("revoke Location = %q", loc)
	}
	if _, err := e.DB.UserByAPIToken(context.Background(), match); err == nil {
		t.Fatal("token still authenticates after the form revoke")
	}
}

func TestTokenRoutesRequireAuthentication(t *testing.T) {
	e := newTestServer(t)
	e.newUser("alice", "correct horse battery", store.RoleUser)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/tokens"},
		{http.MethodPost, "/api/tokens"},
		{http.MethodDelete, "/api/tokens/t-abc"},
	} {
		rec := serve(e, newRequest(e, c.method, c.path))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without credentials = %d, want 401", c.method, c.path, rec.Code)
		}
	}
}
