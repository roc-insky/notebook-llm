package httpapi_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"notebook/internal/store"
)

// previewMaxBody mirrors the endpoint's 256 KB cap.
const previewMaxBody = 256 << 10

// previewRequest posts src to /api/preview with the given Content-Type and a
// fresh session for u.
func previewRequest(e *testEnv, u store.User, contentType, src string) *httptest.ResponseRecorder {
	e.T.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/preview", strings.NewReader(src))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.AddCookie(sessionCookieFor(e, u))
	return serve(e, req)
}

// decodePreview reads the {"html","mermaid"} envelope.
func decodePreview(t *testing.T, rec *httptest.ResponseRecorder) (string, []string) {
	t.Helper()
	var body struct {
		HTML    string   `json:"html"`
		Mermaid []string `json:"mermaid"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode preview %q: %v", rec.Body.String(), err)
	}
	return body.HTML, body.Mermaid
}

// TestPreviewCapsBodySize is the brief's acceptance test, plus the exact
// boundary on both sides.
func TestPreviewCapsBodySize(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "alice-pass-1", store.RoleUser)

	// The brief's shape: a 3 MiB JSON request is refused before it is parsed.
	if w := serveAs(e, alice, http.MethodPost, "/api/preview", strings.Repeat("a", 3<<20)); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize preview got %d (%s), want 413", w.Code, w.Body.String())
	}

	// One byte over the cap, as raw markdown.
	over := previewRequest(e, alice, "text/plain", strings.Repeat("a", previewMaxBody+1))
	if over.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("256 KB+1 raw preview = %d (%s), want 413", over.Code, over.Body.String())
	}
	if code, _ := decodeErrorBody(t, over); code != "payload_too_large" {
		t.Fatalf("oversize code = %q, want payload_too_large", code)
	}

	// One byte over the cap inside the JSON envelope.
	jsonOver := previewRequest(e, alice, "application/json", `{"body":"`+strings.Repeat("a", previewMaxBody+1)+`"}`)
	if jsonOver.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("256 KB+1 JSON preview = %d (%s), want 413", jsonOver.Code, jsonOver.Body.String())
	}

	// Exactly at the cap is accepted.
	at := previewRequest(e, alice, "text/plain", strings.Repeat("a", previewMaxBody))
	if at.Code != http.StatusOK {
		t.Fatalf("256 KB preview = %d (%s), want 200", at.Code, at.Body.String())
	}
}

// TestPreviewAcceptsJSONAndRawMarkdown proves both request shapes and the empty
// body case.
func TestPreviewAcceptsJSONAndRawMarkdown(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "alice-pass-1", store.RoleUser)

	raw := previewRequest(e, alice, "text/plain", "# hello\n\n**bold**\n")
	if raw.Code != http.StatusOK {
		t.Fatalf("raw preview = %d (%s), want 200", raw.Code, raw.Body.String())
	}
	rawHTML, _ := decodePreview(t, raw)
	if !strings.Contains(rawHTML, "<h1") || !strings.Contains(rawHTML, "<strong>bold</strong>") {
		t.Fatalf("raw preview html = %q", rawHTML)
	}

	js := previewRequest(e, alice, "application/json", `{"body":"# hello"}`)
	if js.Code != http.StatusOK {
		t.Fatalf("json preview = %d (%s), want 200", js.Code, js.Body.String())
	}
	jsonHTML, _ := decodePreview(t, js)
	if !strings.Contains(jsonHTML, "<h1") {
		t.Fatalf("json preview html = %q", jsonHTML)
	}

	empty := previewRequest(e, alice, "text/plain", "")
	if empty.Code != http.StatusOK {
		t.Fatalf("empty preview = %d (%s), want 200", empty.Code, empty.Body.String())
	}
	if html, _ := decodePreview(t, empty); html != "" {
		t.Fatalf("empty preview html = %q, want empty", html)
	}
}

// TestPreviewKeepsMermaidAsPlaceholder proves the endpoint does not try to bake
// diagrams: it returns the placeholder markup and the collected sources for the
// browser frame.
func TestPreviewKeepsMermaidAsPlaceholder(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "alice-pass-1", store.RoleUser)

	src := "# diagram\n\n```mermaid\ngraph TD\nA-->B\n```\n"
	rec := previewRequest(e, alice, "text/plain", src)
	if rec.Code != http.StatusOK {
		t.Fatalf("mermaid preview = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	html, mermaid := decodePreview(t, rec)
	if !strings.Contains(html, `class="mermaid" data-i="0"`) {
		t.Fatalf("preview html lost the mermaid placeholder: %q", html)
	}
	if strings.Contains(html, "language-mermaid") {
		t.Fatalf("preview html typeset mermaid as code: %q", html)
	}
	if len(mermaid) != 1 || !strings.Contains(mermaid[0], "A-->B") {
		t.Fatalf("mermaid sources = %v, want the graph source", mermaid)
	}
}

// TestPreviewRateLimit proves the per-user token bucket: the first burst is
// served, the next call is a 429 with Retry-After: 1, and another user is
// unaffected.
func TestPreviewRateLimit(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "alice-pass-1", store.RoleUser)
	bob := e.newUser("bob", "bob-pass-1", store.RoleUser)

	// burst = 10, refill = 5/s.
	for i := 0; i < 10; i++ {
		if rec := previewRequest(e, alice, "text/plain", "hi"); rec.Code != http.StatusOK {
			t.Fatalf("burst call %d = %d (%s), want 200", i+1, rec.Code, rec.Body.String())
		}
	}
	limited := previewRequest(e, alice, "text/plain", "hi")
	if limited.Code != http.StatusTooManyRequests {
		t.Fatalf("call after burst = %d (%s), want 429", limited.Code, limited.Body.String())
	}
	if got := limited.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
	if code, _ := decodeErrorBody(t, limited); code != "rate_limited" {
		t.Fatalf("rate-limit code = %q, want rate_limited", code)
	}

	// The bucket is per user, not global.
	if rec := previewRequest(e, bob, "text/plain", "hi"); rec.Code != http.StatusOK {
		t.Fatalf("other user's preview = %d, want 200", rec.Code)
	}
}

// TestPreviewRequiresLogin proves the endpoint is behind RequireUser.
func TestPreviewRequiresLogin(t *testing.T) {
	e := newTestServer(t)
	for i := 0; i < 2; i++ {
		rec := serve(e, newRequest(e, http.MethodPost, "/api/preview", "# hi"))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous preview = %d, want 401", rec.Code)
		}
	}
	// A method other than POST is refused once authenticated.
	alice := e.newUser("alice", "alice-pass-1", store.RoleUser)
	if rec := serveAs(e, alice, http.MethodGet, "/api/preview"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/preview = %d, want 405", rec.Code)
	}
}
