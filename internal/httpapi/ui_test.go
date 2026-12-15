package httpapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// nonceFromBody pulls the per-response nonce out of the page so the CSP header
// can be compared against it.
func nonceFromBody(t *testing.T, body string) string {
	t.Helper()
	m := regexp.MustCompile(`data-nonce="([^"]+)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("page has no data-nonce attribute")
	}
	return m[1]
}

func TestPagesRequireLogin(t *testing.T) {
	e := newTestServer(t)
	for _, target := range []string{"/", "/trash", "/admin/users"} {
		rec := serve(e, newRequest(e, http.MethodGet, target))
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("GET %s: status = %d, want 303", target, rec.Code)
		}
		loc := rec.Header().Get("Location")
		want := "/login?next="
		if target == "/" {
			// next "/" is the default and is omitted.
			want = "/login"
			if loc != want {
				t.Fatalf("GET %s: Location = %q, want %q", target, loc, want)
			}
			continue
		}
		if !strings.HasPrefix(loc, want) {
			t.Fatalf("GET %s: Location = %q, want %s...", target, loc, want)
		}
	}
}

func TestLoginPageIsAnonymous(t *testing.T) {
	e := newTestServer(t)
	rec := serve(e, newRequest(e, http.MethodGet, "/login?next=/edit/abc"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "还没有任何账号") || !strings.Contains(body, "notebook user add") {
		t.Fatalf("empty install must explain how to create the first account")
	}
	if !strings.Contains(body, `name="next" value="/edit/abc"`) {
		t.Fatalf("login page lost the next target")
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("login CSP = %q", csp)
	}
	if strings.Contains(csp, "unsafe-inline") {
		t.Fatalf("login CSP allows inline styles: %q", csp)
	}
	if nonce := nonceFromBody(t, body); !strings.Contains(csp, "'nonce-"+nonce+"'") {
		t.Fatalf("CSP nonce does not match page nonce: %q", csp)
	}
}

// Chrome serializes the Origin header of a form POST as the literal "null"
// when the document was served with Referrer-Policy: no-referrer, and the
// origin check rejects "null". A no-referrer app shell therefore locks every
// real browser out of its own login form while curl and the httptest suite
// keep working, because they set Origin by hand.
func TestFormPagesKeepUsableOrigin(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "correct horse", "")

	login := serve(e, newRequest(e, http.MethodGet, "/login"))
	if got := login.Header().Get("Referrer-Policy"); got != "same-origin" {
		t.Fatalf("login Referrer-Policy = %q, want same-origin", got)
	}
	for _, target := range []string{"/", "/account"} {
		rec := serveAs(e, u, http.MethodGet, target)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d, want 200", target, rec.Code)
		}
		if got := rec.Header().Get("Referrer-Policy"); got != "same-origin" {
			t.Fatalf("GET %s: Referrer-Policy = %q, want same-origin", target, got)
		}
	}

	// The value Chrome sends under no-referrer must stay rejected: relaxing the
	// check instead of the policy would re-open CSRF for sandboxed documents.
	form := url.Values{"username": {"alice"}, "password": {"correct horse"}}
	req := newRequest(e, http.MethodPost, "/login", form.Encode())
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "null")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := serve(e, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("Origin: null status = %d, want 403", rec.Code)
	}
}

func TestLoginSubmitFormRedirects(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "correct horse", "")

	form := url.Values{"username": {"alice"}, "password": {"correct horse"}, "next": {"/trash"}}
	req := newRequest(e, http.MethodPost, "/login", form.Encode())
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := serve(e, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303 (body %q)", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/trash" {
		t.Fatalf("Location = %q, want /trash", loc)
	}
	cookie, ok := findCookie(rec, "sid")
	if !ok || cookie.Value == "" {
		t.Fatalf("login did not set a session cookie")
	}

	req = newRequest(e, http.MethodGet, "/trash")
	req.AddCookie(cookie)
	rec = serve(e, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("trash after login: status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "回收站") {
		t.Fatalf("trash page missing its heading")
	}

	// The form path must not accept a cross-site next target.
	form.Set("next", "//evil.example/x")
	req = newRequest(e, http.MethodPost, "/login", form.Encode())
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = serve(e, req)
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Fatalf("cross-site next: Location = %q, want /", loc)
	}
	_ = u
}

func TestLoginSubmitFormRejectsBadPassword(t *testing.T) {
	e := newTestServer(t)
	e.newUser("bob", "right password", "")

	form := url.Values{"username": {"bob"}, "password": {"wrong"}}
	req := newRequest(e, http.MethodPost, "/login", form.Encode())
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := serve(e, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "用户名或密码不正确") {
		t.Fatalf("wrong-password page lost its inline error")
	}
	if _, ok := findCookie(rec, "sid"); ok {
		t.Fatalf("failed login set a session cookie")
	}
}

func TestLoginFormIsRateLimited(t *testing.T) {
	e := newTestServer(t)
	e.newUser("carol", "right password", "")

	post := func() *http.Request {
		form := url.Values{"username": {"carol"}, "password": {"wrong"}}
		req := newRequest(e, http.MethodPost, "/login", form.Encode())
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return req
	}
	for i := 0; i < 5; i++ {
		serve(e, post())
	}
	rec := serve(e, post())
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatalf("429 response has no Retry-After")
	}
}

func TestEditorUnknownNoteIs404(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("dave", "pw", "")

	for _, target := range []string{"/edit/not-a-ulid", "/edit/01ARZ3NDEKTSV4RRFFQ69G5FAV"} {
		rec := serveAs(e, u, http.MethodGet, target)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: status = %d, want 404", target, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "没有找到这一页") {
			t.Fatalf("GET %s: missing not-found copy", target)
		}
	}
}

func TestListAndEditorPages(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("erin", "pw", "")

	rec := serveAs(e, u, http.MethodPost, "/api/notes", `{"title":"第一篇"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create note: status = %d, body %q", rec.Code, rec.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID == "" {
		t.Fatalf("create note: bad body %q (%v)", rec.Body.String(), err)
	}

	rec = serveAs(e, u, http.MethodGet, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("list: status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "第一篇") || !strings.Contains(body, "/edit/"+created.ID) {
		t.Fatalf("list page missing the note row")
	}
	if !strings.Contains(body, `href="/n/`+created.ID+`/"`) {
		t.Fatalf("list page missing the artifact link")
	}
	if !strings.Contains(body, `data-share-note="`+created.ID+`"`) {
		t.Fatalf("list page missing the share button")
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "'nonce-"+nonceFromBody(t, body)+"'") {
		t.Fatalf("list CSP nonce does not match page nonce: %q", csp)
	}

	rec = serveAs(e, u, http.MethodGet, "/edit/"+created.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("editor: status = %d, body %q", rec.Code, rec.Body.String())
	}
	body = rec.Body.String()
	for _, want := range []string{
		`data-note-id="` + created.ID + `"`,
		`data-revision="`,
		`id="note-body"`,
		`id="conflict-banner"`,
		`id="preview"`,
		`/static/editor.js`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("editor page missing %q", want)
		}
	}
	if strings.Contains(body, "<script>") {
		t.Fatalf("editor page must not use inline scripts")
	}
}

// TestListPagination pins the list pager: 30 rows a page, a count line, and
// prev/next links that keep the search query. Bad page values fall back to the
// first page without a redirect; a page past the end clamps to the last one.
func TestListPagination(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("frank", "pw", "")

	const totalNotes = 35
	for i := 1; i <= totalNotes; i++ {
		title := "分页" + fmt.Sprintf("%02d", i)
		rec := serveAs(e, u, http.MethodPost, "/api/notes", "{\"title\":\""+title+"\"}")
		if rec.Code != http.StatusCreated {
			t.Fatalf("create note %d: status = %d, body %q", i, rec.Code, rec.Body.String())
		}
	}

	get := func(target string) string {
		t.Helper()
		rec := serveAs(e, u, http.MethodGet, target)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d, body %q", target, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	rows := func(body string) int {
		return strings.Count(body, "class=\"note-row\"")
	}

	// Page one: the full page, a live next link, no previous link at all.
	body := get("/")
	if got := rows(body); got != 30 {
		t.Fatalf("GET /: %d rows, want 30", got)
	}
	if !strings.Contains(body, "共 35 篇 · 第 1 / 2 页") {
		t.Fatalf("GET /: missing the count line: %s", body)
	}
	if !strings.Contains(body, "href=\"/?page=2\"") {
		t.Fatalf("GET /: missing the next link: %s", body)
	}
	if strings.Contains(body, "page=0") {
		t.Fatalf("GET /: page one links to page 0: %s", body)
	}
	if !strings.Contains(body, "aria-disabled=\"true\"") {
		t.Fatalf("GET /: the disabled previous control must be announced: %s", body)
	}

	// Page two: the remainder, a live previous link, no next link.
	body = get("/?page=2")
	if got := rows(body); got != 5 {
		t.Fatalf("GET /?page=2: %d rows, want 5", got)
	}
	if !strings.Contains(body, "第 2 / 2 页") {
		t.Fatalf("GET /?page=2: missing the count line: %s", body)
	}
	if !strings.Contains(body, "href=\"/?page=1\"") {
		t.Fatalf("GET /?page=2: missing the previous link: %s", body)
	}
	if strings.Contains(body, "page=3") {
		t.Fatalf("GET /?page=2: links past the last page: %s", body)
	}

	// Out of range clamps to the last page rather than 404 or an empty page.
	if got := rows(get("/?page=99")); got != 5 {
		t.Fatalf("GET /?page=99: %d rows, want 5", got)
	}
	// Junk and zero fall back to the first page, with no redirect.
	if got := rows(get("/?page=abc")); got != 30 {
		t.Fatalf("GET /?page=abc: %d rows, want 30", got)
	}
	if got := rows(get("/?page=0")); got != 30 {
		t.Fatalf("GET /?page=0: %d rows, want 30", got)
	}

	// A search keeps its query on both links.
	body = get("/?q=" + url.QueryEscape("分页") + "&page=2")
	if got := rows(body); got != 5 {
		t.Fatalf("GET /?q=...&page=2: %d rows, want 5", got)
	}
	if !strings.Contains(body, "共 35 篇") {
		t.Fatalf("search pager lost the filtered total: %s", body)
	}
	if !strings.Contains(body, "q=%E5%88%86%E9%A1%B5") || !strings.Contains(body, "page=1") {
		t.Fatalf("search pager lost q or the page link: %s", body)
	}

	// No matches means no pager at all.
	body = get("/?q=zzz")
	if strings.Contains(body, "class=\"pager\"") {
		t.Fatalf("GET /?q=zzz: empty result still shows a pager: %s", body)
	}
	if !strings.Contains(body, "没有匹配") {
		t.Fatalf("GET /?q=zzz: missing the no-match copy")
	}
}

func TestLoginPageHintWithAccounts(t *testing.T) {
	e := newTestServer(t)
	e.newUser("alice", "pw", "")
	rec := serve(e, newRequest(e, http.MethodGet, "/login"))
	body := rec.Body.String()
	if !strings.Contains(body, "忘记密码请联系管理员") {
		t.Fatalf("login page missing the password hint")
	}
	if strings.Contains(body, "还没有任何账号") {
		t.Fatalf("login page claims an empty install with one account")
	}
}

func TestPreviewFrameRequiresLogin(t *testing.T) {
	e := newTestServer(t)
	if rec := serve(e, newRequest(e, http.MethodGet, "/preview-frame")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous preview frame = %d, want 401", rec.Code)
	}
}

func TestPreviewFrameIsStandalone(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	id := "01ARZ3NDEKTSV4RRFFQ69G5FAV"

	rec := serveAs(e, alice, http.MethodGet, "/preview-frame?note="+id)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `data-assets-base="/n/`+id+`/assets/"`) {
		t.Fatalf("preview frame lost the assets base")
	}
	if !strings.Contains(body, "/static/note.css") || !strings.Contains(body, `id="doc"`) {
		t.Fatalf("preview frame is missing its stylesheet or document node")
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-ancestors 'self'") {
		t.Fatalf("preview CSP must allow this origin to embed it: %q", csp)
	}

	rec = serveAs(e, alice, http.MethodGet, "/preview-frame")
	if !strings.Contains(rec.Body.String(), `data-assets-base=""`) {
		t.Fatalf("preview frame without a note id should have no assets base")
	}
}

func TestTrashPageListsDeletedNotes(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("frank", "pw", "")

	rec := serveAs(e, u, http.MethodPost, "/api/notes", `{"title":"要删的"}`)
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID == "" {
		t.Fatalf("create note: %q (%v)", rec.Body.String(), err)
	}
	if rec := serveAs(e, u, http.MethodDelete, "/api/notes/"+created.ID); rec.Code != http.StatusNoContent {
		t.Fatalf("delete note: status = %d", rec.Code)
	}

	rec = serveAs(e, u, http.MethodGet, "/trash")
	if rec.Code != http.StatusOK {
		t.Fatalf("trash: status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "要删的") || !strings.Contains(body, `data-restore-note="`+created.ID+`"`) {
		t.Fatalf("trash page missing the deleted note row")
	}
	if strings.Contains(body, "data-share-note=") {
		t.Fatalf("trash page must not offer sharing")
	}
}

func TestAdminPageIsAdminOnly(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("root", "pw", "admin")
	member := e.newUser("gina", "pw", "")

	rec := serveAs(e, member, http.MethodGet, "/admin/users")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("member on /admin/users: status = %d, want 404", rec.Code)
	}

	rec = serveAs(e, admin, http.MethodGet, "/admin/users")
	if rec.Code != http.StatusOK {
		t.Fatalf("admin on /admin/users: status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "gina") {
		t.Fatalf("admin page missing the other account")
	}
}

func TestPageAssetsAreVersioned(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("vera", "vera-password", "")
	body := serveAs(e, u, http.MethodGet, "/").Body.String()
	m := regexp.MustCompile(`/static/app\.css\?v=([0-9a-f]{10})`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("list page does not version app.css: %q", body[:200])
	}
	rec := serve(e, newRequest(e, http.MethodGet, "/static/app.css?v="+m[1]))
	if rec.Code != http.StatusOK {
		t.Fatalf("versioned app.css: status = %d", rec.Code)
	}
}

func TestStaticAssetsAreServed(t *testing.T) {
	e := newTestServer(t)

	rec := serve(e, newRequest(e, http.MethodGet, "/static/app.css"))
	if rec.Code != http.StatusOK {
		t.Fatalf("app.css: status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		t.Fatalf("app.css: Content-Type = %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "--paper") {
		t.Fatalf("app.css is missing its tokens")
	}

	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("app.css: Cache-Control = %q, want immutable", cc)
	}

	rec = serve(e, newRequest(e, http.MethodGet, "/static/mermaid.min.js"))
	if rec.Code != http.StatusOK {
		t.Fatalf("mermaid.min.js: status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("mermaid.min.js: Content-Type = %q", ct)
	}
	if rec.Body.Len() < 1_000_000 {
		t.Fatalf("mermaid.min.js looks truncated: %d bytes", rec.Body.Len())
	}
}

func TestUnknownPathRendersNotFoundPage(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("hugo", "pw", "")

	rec := serveAs(e, u, http.MethodGet, "/no-such-page")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "没有找到这一页") {
		t.Fatalf("unknown path did not render the not-found page")
	}

	rec = serve(e, newRequest(e, http.MethodGet, "/no-such-page"))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("anonymous unknown path: status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/login?next=") {
		t.Fatalf("anonymous unknown path: Location = %q", loc)
	}
}

func TestLogoutFormClearsSession(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("ivy", "pw", "")
	cookie := sessionCookieFor(e, u)

	req := newRequest(e, http.MethodPost, "/logout")
	req.AddCookie(cookie)
	rec := serve(e, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/login" {
		t.Fatalf("Location = %q, want /login", loc)
	}
	if n := countSessions(t, e.DB); n != 0 {
		t.Fatalf("sessions after logout = %d, want 0", n)
	}
	req = newRequest(e, http.MethodGet, "/")
	req.AddCookie(cookie)
	rec = serve(e, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("session survived logout: status = %d", rec.Code)
	}
}
