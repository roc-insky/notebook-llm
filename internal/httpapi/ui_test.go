package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"notebook/internal/upload"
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
	for _, target := range []string{"/", "/trash", "/tags", "/admin/users"} {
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

func TestEditorPageShowsUploadPolicy(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "笔记", "body")
	raw, err := upload.Encode(upload.Policy{Extensions: []string{"pdf", "doc"}, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if err := e.DB.SetSetting(context.Background(), upload.SettingKey, raw); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	rec := serveAs(e, alice, http.MethodGet, "/edit/"+n.ID)
	body := rec.Body.String()
	for _, want := range []string{
		`data-upload-exts="pdf doc"`,
		`data-upload-max-mb="1"`,
		`id="upload-file"`,
		`id="upload-input"`,
		`accept=".pdf,.doc"`,
		`title="上传文件（pdf doc）"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("editor page missing %q", want)
		}
	}
}

func TestEditorPageWithEmptyUploadPolicy(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "笔记", "body")
	raw, err := upload.Encode(upload.Policy{Extensions: []string{}, MaxBytes: 10 << 20})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if err := e.DB.SetSetting(context.Background(), upload.SettingKey, raw); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	rec := serveAs(e, alice, http.MethodGet, "/edit/"+n.ID)
	body := rec.Body.String()
	for _, want := range []string{
		`data-upload-exts=""`,
		`data-upload-max-mb="10"`,
		`accept=""`,
		`title="附件上传已关闭"`,
		`disabled`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("editor page missing %q", want)
		}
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

// TestTagsPages covers the server-rendered tag surface: the nav entry, the
// management page, filtering and pagination on the list page, the public
// status indicator, and escaping of hostile tag names.
func TestTagsPages(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("taylor", "pw", "")

	mkTag := func(name string) string {
		t.Helper()
		rec := serveAs(e, u, http.MethodPost, "/api/tags", `{"name":`+quoteJSON(name)+`}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create tag %q: status = %d, body %q", name, rec.Code, rec.Body.String())
		}
		var tag struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &tag); err != nil || tag.ID == "" {
			t.Fatalf("create tag %q: bad body %q (%v)", name, rec.Body.String(), err)
		}
		return tag.ID
	}
	work := mkTag("工作")
	hostileName := `阅读 <script>alert(1)</script> & "记"`
	hostile := mkTag(hostileName)
	unused := mkTag("未使用")

	// Every app page has the tag management entry in its nav.
	listBody := serveAs(e, u, http.MethodGet, "/").Body.String()
	if !strings.Contains(listBody, `href="/tags"`) || !strings.Contains(listBody, ">标签<") {
		t.Fatalf("list page nav is missing the tags entry")
	}

	// The management page lists every tag, used or not, and offers the
	// create and share controls.
	rec := serveAs(e, u, http.MethodGet, "/tags")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /tags: status = %d, body %q", rec.Code, rec.Body.String())
	}
	tagsBody := rec.Body.String()
	for _, want := range []string{
		"id=\"tag-create-form\"",
		"工作",
		"未使用",
		"30 分钟",
		"生成链接",
		"href=\"/?tag=" + work + "\"",
	} {
		if !strings.Contains(tagsBody, want) {
			t.Fatalf("tags page missing %q", want)
		}
	}
	if strings.Contains(tagsBody, "<script>alert(1)</script>") || !strings.Contains(tagsBody, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("tags page did not escape the tag name")
	}
	if unused == "" || !strings.Contains(tagsBody, "共 0 篇笔记") {
		t.Fatalf("tags page should show an unused tag with a zero note count")
	}

	// Searching tags is server-rendered and keeps the page usable.
	searchBody := serveAs(e, u, http.MethodGet, "/tags?q="+url.QueryEscape("工作")).Body.String()
	if !strings.Contains(searchBody, "工作") || strings.Contains(searchBody, "未使用") {
		t.Fatalf("tag search did not filter to the matching tag")
	}
	noTagBody := serveAs(e, u, http.MethodGet, "/tags?q="+url.QueryEscape("不存在")).Body.String()
	if !strings.Contains(noTagBody, "没有匹配") {
		t.Fatalf("tag search with no match is missing its empty state")
	}

	// Create 35 notes that all carry the work tag and match the keyword.
	const totalTagged = 35
	firstNoteID := ""
	firstRevision := 0
	for i := 1; i <= totalTagged; i++ {
		title := "分页笔记 " + fmt.Sprintf("%02d", i)
		payload := `{"title":` + quoteJSON(title) + `,"tagIds":[` + quoteJSON(work) + `]}`
		rec := serveAs(e, u, http.MethodPost, "/api/notes", payload)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create tagged note %d: status = %d, body %q", i, rec.Code, rec.Body.String())
		}
		if i == 1 {
			var note struct {
				ID       string `json:"id"`
				Revision int    `json:"revision"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &note); err != nil || note.ID == "" {
				t.Fatalf("create tagged note: bad body %q (%v)", rec.Body.String(), err)
			}
			firstNoteID = note.ID
			firstRevision = note.Revision
		}
	}
	// Give the first note a second tag whose name needs escaping.
	rec = serveAs(e, u, http.MethodPut, "/api/notes/"+firstNoteID,
		`{"revision":`+fmt.Sprint(firstRevision)+`,"tagIds":[`+quoteJSON(work)+`,`+quoteJSON(hostile)+`]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("tag first note: status = %d, body %q", rec.Code, rec.Body.String())
	}

	// The list page shows clickable tags and escapes the hostile name.
	// Filter to the note under test: its tag update can move it to page one
	// when fixture creation and update span different timestamp seconds.
	rec = serveAs(e, u, http.MethodGet, "/?tag="+hostile)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET list filtered by hostile tag: status = %d", rec.Code)
	}
	listBody = rec.Body.String()
	if !strings.Contains(listBody, `class="tag-link" href="/?tag=`+work+`"`) {
		t.Fatalf("list rows are missing the clickable work tag")
	}
	if !strings.Contains(listBody, `class="tag-link" href="/?tag=`+hostile+`"`) {
		t.Fatalf("list rows are missing the clickable hostile tag")
	}
	if strings.Contains(listBody, "<script>alert(1)</script>") || !strings.Contains(listBody, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("list page did not escape the tag name")
	}

	// Filter plus keyword pagination keeps both conditions and the tag links
	// always drop the page parameter (switching filters starts at page one).
	rec = serveAs(e, u, http.MethodGet, "/?tag="+work+"&q="+url.QueryEscape("分页")+"&page=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered page 2: status = %d", rec.Code)
	}
	page2 := rec.Body.String()
	if got := strings.Count(page2, `class="note-row"`); got != 5 {
		t.Fatalf("filtered page 2: %d rows, want 5", got)
	}
	if !strings.Contains(page2, "共 35 篇 · 第 2 / 2 页") {
		t.Fatalf("filtered page 2: missing the filtered total")
	}
	for _, want := range []string{"tag=" + work, "q=%E5%88%86%E9%A1%B5", "page=1"} {
		if !strings.Contains(page2, want) {
			t.Fatalf("filtered page 2: previous link lost %q", want)
		}
	}
	if strings.Contains(page2, "page=3") {
		t.Fatalf("filtered page 2: links past the last page")
	}
	tagLinkRE := regexp.MustCompile(`class="tag-link" href="([^"]+)"`)
	tagLinks := tagLinkRE.FindAllStringSubmatch(page2, -1)
	if len(tagLinks) == 0 {
		t.Fatalf("filtered page 2: no tag links found")
	}
	for _, m := range tagLinks {
		if strings.Contains(m[1], "page=") {
			t.Fatalf("switching a tag filter kept the page parameter: %s", m[1])
		}
		if !strings.Contains(m[1], "q=%E5%88%86%E9%A1%B5") {
			t.Fatalf("tag filter link dropped the active keyword: %s", m[1])
		}
	}
	prevRE := regexp.MustCompile(`href="([^"]*page=1[^"]*)"`)
	if m := prevRE.FindStringSubmatch(page2); m == nil || !strings.Contains(m[1], "tag="+work) || !strings.Contains(m[1], "q=%E5%88%86%E9%A1%B5") {
		t.Fatalf("filtered page 2: previous link = %v, want page, tag and q", m)
	}

	// Filtered search with no hits has no pager and says what was searched.
	emptyBody := serveAs(e, u, http.MethodGet, "/?tag="+work+"&q=zzz").Body.String()
	if strings.Contains(emptyBody, `class="pager"`) || !strings.Contains(emptyBody, "没有匹配") {
		t.Fatalf("filtered no-match page should have no pager and a clear message")
	}

	// Another account's tag id behaves like a missing tag and never leaks its name.
	bob := e.newUser("bob", "pw", "")
	bobTagRec := serveAs(e, bob, http.MethodPost, "/api/tags", `{"name":"秘密"}`)
	var bobTag struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(bobTagRec.Body.Bytes(), &bobTag); err != nil || bobTag.ID == "" {
		t.Fatalf("bob create tag: %q (%v)", bobTagRec.Body.String(), err)
	}
	foreignBody := serveAs(e, u, http.MethodGet, "/?tag="+bobTag.ID).Body.String()
	if !strings.Contains(foreignBody, "没有找到这个标签") || strings.Contains(foreignBody, "秘密") {
		t.Fatalf("foreign tag filter should look missing without leaking its name")
	}

	// Sharing a tag marks its notes as public on the list page. The tags page
	// then shows both link types with their times, and never the raw token.
	for _, payload := range []string{
		`{"lifetime":"long"}`,
	} {
		rec = serveAs(e, u, http.MethodPost, "/api/tags/"+work+"/shares", payload)
		if rec.Code != http.StatusCreated {
			t.Fatalf("share work tag: status = %d, body %q", rec.Code, rec.Body.String())
		}
	}
	rec = serveAs(e, u, http.MethodPost, "/api/tags/"+hostile+"/shares", `{"lifetime":"30m"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("share hostile tag: status = %d, body %q", rec.Code, rec.Body.String())
	}
	listBody = serveAs(e, u, http.MethodGet, "/").Body.String()
	if !strings.Contains(listBody, `class="public-mark"`) {
		t.Fatalf("list page is missing the public status marker for shared tags")
	}
	tagsBody = serveAs(e, u, http.MethodGet, "/tags").Body.String()
	for _, want := range []string{"长期链接", "30 分钟链接", "有效至", "data-revoke-share=", "data-replace-share="} {
		if !strings.Contains(tagsBody, want) {
			t.Fatalf("tags page after sharing missing %q", want)
		}
	}
	if strings.Contains(tagsBody, "/collections/") || strings.Contains(tagsBody, "ct_") {
		t.Fatalf("tags page leaked a collection capability token")
	}

	// The editor receives saved and shared tag state from the server and shows
	// a persistent banner naming the saved tags that are public right now.
	rec = serveAs(e, u, http.MethodGet, "/edit/"+firstNoteID)
	if rec.Code != http.StatusOK {
		t.Fatalf("editor: status = %d, body %q", rec.Code, rec.Body.String())
	}
	editorBody := rec.Body.String()
	for _, want := range []string{
		`id="tag-banner"`,
		`id="tag-state"`,
		`id="tag-search"`,
		`id="tag-chips"`,
		`data-remove-tag="` + work + `"`,
		`data-remove-tag="` + hostile + `"`,
	} {
		if !strings.Contains(editorBody, want) {
			t.Fatalf("editor page missing %q", want)
		}
	}
	if strings.Contains(editorBody, `id="tag-banner" hidden`) {
		t.Fatalf("editor banner should be visible when saved tags are shared")
	}
	stateRE := regexp.MustCompile(`(?s)id="tag-state"[^>]*>(.*?)</textarea>`)
	stateMatch := stateRE.FindStringSubmatch(editorBody)
	if stateMatch == nil {
		t.Fatalf("editor page has no tag-state payload")
	}
	var tagState struct {
		TagIDs       []string `json:"tagIds"`
		SharedTagIDs []string `json:"sharedTagIds"`
	}
	if err := json.Unmarshal([]byte(htmlUnescape(stateMatch[1])), &tagState); err != nil {
		t.Fatalf("editor tag-state JSON: %v", err)
	}
	if len(tagState.TagIDs) != 2 || len(tagState.SharedTagIDs) != 2 {
		t.Fatalf("editor tag-state = %+v, want two saved and two shared tags", tagState)
	}
	// The banner names both public tags, with the hostile one escaped.
	if !strings.Contains(editorBody, "公开") || strings.Contains(editorBody, "<script>alert(1)</script>") {
		t.Fatalf("editor banner lost its public tag labels or failed to escape them")
	}
	if !strings.Contains(editorBody, "工作") || !strings.Contains(editorBody, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("editor banner should name saved public tags")
	}

	if firstNoteID == "" || hostile == "" {
		t.Fatalf("test setup incomplete")
	}
}

// quoteJSON makes a JSON string literal for test payloads built by hand.
func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// htmlUnescape reverses the escaping the template applies inside the hidden
// textarea that carries the editor's tag state.
func htmlUnescape(s string) string {
	r := strings.NewReplacer(
		"&amp;", "&",
		"&lt;", "<",
		"&gt;", ">",
		"&#34;", `"`,
		"&#39;", "'",
		"&#43;", "+",
	)
	return r.Replace(s)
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
