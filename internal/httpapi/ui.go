package httpapi

// The HTML surface: server-rendered pages for the login form, the note list,
// the editor, the trash and the accounts list. Every page is a small template
// parsed from web.FS; only the editor ships real JavaScript, and the preview
// frame keeps that JavaScript away from the page DOM.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"notebook/internal/account"
	"notebook/internal/auth"
	"notebook/internal/note"
	"notebook/internal/store"
	"notebook/web"
)

// staticFS is dist/ inside the embedded frontend.
var staticFS = func() fs.FS {
	sub, err := fs.Sub(web.FS, "dist")
	if err != nil {
		// The embed directive guarantees dist/ exists in the binary.
		panic("httpapi: embedded dist: " + err.Error())
	}
	return sub
}()

// assetVersion is a short digest of everything under dist/. Templates append it
// as a query string so browsers may cache an asset forever; a new binary means
// new URLs, and an old tab can never mix yesterday's JavaScript with today's
// HTML.
var assetVersion = sync.OnceValue(func() string {
	h := sha256.New()
	err := fs.WalkDir(staticFS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, readErr := fs.ReadFile(staticFS, path)
		if readErr != nil {
			return readErr
		}
		fmt.Fprintf(h, "%s\x00%d\x00", path, len(data))
		h.Write(data)
		return nil
	})
	if err != nil {
		// A digest failure must not take the app down; "dev" simply means
		// browsers revalidate on the next build.
		return "dev"
	}
	return hex.EncodeToString(h.Sum(nil))[:10]
})

// pageFuncs are available to every page template.
var pageFuncs = template.FuncMap{
	"asset": func(name string) string {
		return "/static/" + name + "?v=" + assetVersion()
	},
}

// pages holds one parsed template set per page. Parsing happens once per
// process; a template error is a build error, not a runtime condition, but it
// is reported as a 500 rather than crashing a running server.
var pages = sync.OnceValues(func() (map[string]*template.Template, error) {
	names := []string{"login", "list", "tags", "trash", "admin", "admin_uploads", "editor", "account", "notfound"}
	out := make(map[string]*template.Template, len(names)+1)
	for _, name := range names {
		t, err := template.New(name).Funcs(pageFuncs).ParseFS(web.FS, "templates/base.html", "templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		out[name] = t
	}
	// The preview frame is a document of its own: no app shell, no appbar.
	frame, err := template.New("preview-frame").Funcs(pageFuncs).ParseFS(web.FS, "templates/preview-frame.html")
	if err != nil {
		return nil, fmt.Errorf("parse preview-frame: %w", err)
	}
	out["preview-frame"] = frame
	// The tag collection is also a document of its own: it is served through
	// a capability URL, has no app shell, and must not load app assets.
	collection, err := template.New("tag-collection").Funcs(pageFuncs).ParseFS(web.FS, "templates/tag-collection.html")
	if err != nil {
		return nil, fmt.Errorf("parse tag-collection: %w", err)
	}
	out["tag-collection"] = collection
	return out, nil
})

// appCSP is the application shell policy. style-src carries a nonce so
// CodeMirror's runtime styles are allowed without a blanket 'unsafe-inline'.
const appCSP = "default-src 'none'; script-src 'self'; style-src 'self' 'nonce-%s'; " +
	"img-src 'self' data:; connect-src 'self'; frame-src 'self'; base-uri 'none'; " +
	"form-action 'self'; frame-ancestors 'none'"

// frameCSP is the policy for /preview-frame. The frame may only be embedded by
// this origin; mermaid injects its own <style> elements, so inline styles are
// allowed inside the frame and nowhere else.
const frameCSP = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'; " +
	"frame-ancestors 'self'"

// newNonce returns a fresh 144-bit nonce, base64url encoded. It is generated
// per response from crypto/rand and never derived from the request.
func newNonce() (string, error) {
	buf := make([]byte, 18)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// writePage renders a page template with the common HTML headers. name is the
// page file under templates/.
func writePage(w http.ResponseWriter, status int, name, csp string, data any) {
	all, err := pages()
	if err != nil {
		log.Printf("httpapi: load page templates: %v", err)
		http.Error(w, "页面模板加载失败", http.StatusInternalServerError)
		return
	}
	t, ok := all[name]
	if !ok {
		log.Printf("httpapi: unknown page template %q", name)
		http.Error(w, "页面模板加载失败", http.StatusInternalServerError)
		return
	}
	tmplName := "base.html"
	if name == "preview-frame" {
		tmplName = "preview-frame.html"
	}

	// Render into a buffer first: a template failure must not leave a
	// half-written page with a 200 status line already on the wire.
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, tmplName, data); err != nil {
		log.Printf("httpapi: render page %s: %v", name, err)
		http.Error(w, "页面渲染失败", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	// Chrome serializes the Origin header of a form POST as the literal
	// "null" when the document was served with Referrer-Policy: no-referrer,
	// and CheckOrigin rejects "null". A no-referrer app shell therefore makes
	// login impossible in a real browser while every curl-based test passes.
	// same-origin still keeps the path out of cross-site requests.
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Security-Policy", csp)
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

// writeTagCollectionPage renders the standalone tag collection page. It is a
// capability document, so it uses no-referrer and never caches.
func writeTagCollectionPage(w http.ResponseWriter, status int, data any) {
	all, err := pages()
	if err != nil {
		log.Printf("httpapi: load page templates: %v", err)
		http.Error(w, "页面模板加载失败", http.StatusInternalServerError)
		return
	}
	t, ok := all["tag-collection"]
	if !ok {
		log.Printf("httpapi: unknown page template %q", "tag-collection")
		http.Error(w, "页面模板加载失败", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "tag-collection.html", data); err != nil {
		log.Printf("httpapi: render page tag-collection: %v", err)
		http.Error(w, "页面渲染失败", http.StatusInternalServerError)
		return
	}
	setTagCollectionPageHeaders(w.Header())
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

// pageUser returns the authenticated user or redirects an anonymous visitor to
// the login page with a next target.
func (s *Server) pageUser(w http.ResponseWriter, r *http.Request) (auth.User, bool) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		http.Redirect(w, r, loginRedirectURL(r.URL.RequestURI()), http.StatusSeeOther)
		return auth.User{}, false
	}
	return u, true
}

// loginRedirectURL builds the login URL for an anonymous visitor. A next of
// "/" is the default and is left out so the common case stays /login.
func loginRedirectURL(raw string) string {
	next := safeNext(raw)
	if next == "/" {
		return "/login"
	}
	return "/login?next=" + nextQuery(next)
}

// nextQuery escapes a same-site path for the ?next= parameter.
func nextQuery(raw string) string {
	return url.QueryEscape(raw)
}

// safeNext accepts a same-site path and replaces anything else with "/".
// It refuses the login page itself so a redirect cannot loop.
func safeNext(raw string) string {
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return "/"
	}
	if strings.IndexFunc(raw, func(c rune) bool { return c < 0x20 || c == '\\' }) >= 0 {
		return "/"
	}
	if raw == "/login" || strings.HasPrefix(raw, "/login?") || strings.HasPrefix(raw, "/login#") {
		return "/"
	}
	return raw
}

func (s *Server) handleStatic() http.Handler {
	fileServer := http.StripPrefix("/static", http.FileServer(http.FS(staticFS)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Asset URLs carry assetVersion, so a cached copy can never go stale
		// against a newer binary.
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		fileServer.ServeHTTP(w, r)
	})
}

// ---------- login ----------

type loginPage struct {
	Title    string
	Nonce    string
	Error    string
	Next     string
	Username string
	// Empty is true when no account exists yet. A fresh install has no way to
	// sign in from the browser, so the page has to say how to create the first
	// user instead of letting the operator guess.
	Empty bool
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := auth.UserFrom(r.Context()); ok {
		http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusSeeOther)
		return
	}
	s.renderLogin(w, r, http.StatusOK, "", r.URL.Query().Get("next"), "")
}

func (s *Server) renderLogin(w http.ResponseWriter, r *http.Request, status int, message, next, username string) {
	nonce, err := newNonce()
	if err != nil {
		http.Error(w, "页面渲染失败", http.StatusInternalServerError)
		return
	}
	empty := false
	if s.db != nil {
		if users, err := s.db.ListUsers(r.Context()); err == nil && len(users) == 0 {
			empty = true
		}
	}
	writePage(w, status, "login", fmt.Sprintf(appCSP, nonce), loginPage{
		Title:    "登录 · 笔记",
		Nonce:    nonce,
		Error:    message,
		Next:     safeNext(next),
		Username: username,
		Empty:    empty,
	})
}

func (s *Server) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, loginBodyLimit)
	if err := r.ParseForm(); err != nil {
		status := http.StatusBadRequest
		message := "请求格式不对，重新输入一次。"
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
			message = "请求过大，精简后重新登录。"
		}
		s.renderLogin(w, r, status, message, r.PostFormValue("next"), r.PostFormValue("username"))
		return
	}

	rawUsername := r.PostFormValue("username")
	username, nameErr := account.NormalizeUsername(rawUsername)
	password := r.PostFormValue("password")
	next := safeNext(r.PostFormValue("next"))

	peer := clientIP(r)
	ipKey := "ip:" + peer
	if isLoopback(peer) {
		// Same reasoning as the JSON login: behind the ssh tunnel every peer
		// is 127.0.0.1, so only the per-username bucket is meaningful.
		ipKey = ""
	}
	userKey := "user:" + strings.TrimSpace(rawUsername)

	if (ipKey != "" && !s.limiter.allow(ipKey)) || !s.limiter.allow(userKey) {
		w.Header().Set("Retry-After", strconv.Itoa(int(loginWindow/time.Second)))
		s.renderLogin(w, r, http.StatusTooManyRequests, "尝试次数太多，五分钟后再试。", next, username)
		return
	}

	if strings.TrimSpace(rawUsername) == "" || password == "" {
		s.pageLoginFailed(ipKey, userKey)
		s.renderLogin(w, r, http.StatusBadRequest, "请输入用户名和密码。", next, rawUsername)
		return
	}
	// Same account rules as the JSON login and the admin API. A name that does
	// not fit them cannot exist, so answer as a failed login rather than
	// explaining the rule on the form.
	if nameErr != nil || account.ValidatePassword(password) != nil {
		s.pageLoginFailed(ipKey, userKey)
		s.renderLogin(w, r, http.StatusUnauthorized, "用户名或密码不正确。", next, rawUsername)
		return
	}
	if s.db == nil {
		http.Error(w, "service unavailable", http.StatusInternalServerError)
		return
	}

	u, err := s.db.UserByName(r.Context(), username)
	switch {
	case errors.Is(err, store.ErrNotFound):
		auth.VerifyDummy(password)
		s.pageLoginFailed(ipKey, userKey)
		s.renderLogin(w, r, http.StatusUnauthorized, "用户名或密码不正确。", next, username)
		return
	case err != nil:
		http.Error(w, "service unavailable", http.StatusInternalServerError)
		return
	}

	if u.Disabled {
		auth.VerifyPassword(u.Hash, password)
		s.pageLoginFailed(ipKey, userKey)
		s.renderLogin(w, r, http.StatusUnauthorized, "用户名或密码不正确。", next, username)
		return
	}
	if !auth.VerifyPassword(u.Hash, password) {
		s.pageLoginFailed(ipKey, userKey)
		s.renderLogin(w, r, http.StatusUnauthorized, "用户名或密码不正确。", next, username)
		return
	}

	token, err := s.db.CreateSession(r.Context(), u.ID, store.SessionTTL)
	if err != nil {
		http.Error(w, "service unavailable", http.StatusInternalServerError)
		return
	}
	if ipKey != "" {
		s.limiter.reset(ipKey)
	}
	s.limiter.reset(userKey)
	auth.SetSessionCookie(w, r, token, store.SessionTTL)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// pageLoginFailed records the failure against both buckets.
func (s *Server) pageLoginFailed(ipKey, userKey string) {
	if ipKey != "" {
		s.limiter.fail(ipKey)
	}
	s.limiter.fail(userKey)
}

// handleLogoutPage is the form-based logout. It always ends at /login, so a
// stale cookie still gets the browser to a clean state.
func (s *Server) handleLogoutPage(w http.ResponseWriter, r *http.Request) {
	token := ""
	if c, err := r.Cookie(auth.CookieName); err == nil {
		token = c.Value
	}
	auth.ClearSessionCookie(w, r)
	if s.db != nil && token != "" {
		if err := s.db.DeleteSession(r.Context(), token); err != nil {
			log.Printf("httpapi: delete session on logout: %v", err)
		}
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---------- shared view types ----------

type basePage struct {
	Title    string
	Nonce    string
	Nav      string
	Username string
	IsAdmin  bool
}

func newBasePage(u auth.User, title, nav, nonce string) basePage {
	return basePage{
		Title:    title,
		Nonce:    nonce,
		Nav:      nav,
		Username: u.Username,
		IsAdmin:  u.Role == store.RoleAdmin,
	}
}

// ---------- list ----------

// listTag is a tag as shown on the list page: its id, name and the filter
// link (which keeps the current keyword but drops the page number).
type listTag struct {
	ID   string
	Name string
	URL  string
}

type listNote struct {
	ID          string
	Title       string
	Date        string
	FullTime    string
	Datetime    string
	Status      string
	ArtifactURL string
	Tags        []listTag
	Public      bool
}

type listGroup struct {
	ID    string
	Label string
	Notes []listNote
}

// notesPageSize is the list page size: thirty rows, then prev/next. It lives
// here rather than beside notesDefaultLimit because the JSON API keeps its own
// limits; the two must be free to differ.
const notesPageSize = 30

type listPageData struct {
	basePage
	Query       string
	EmptyAll    bool
	NoMatch     bool
	NoMatchText string
	Groups      []listGroup
	Page        int
	TotalPages  int
	TotalNotes  int
	PrevURL     string
	NextURL     string
	ShowPager   bool
	ActiveTag   *listTag
	ClearTagURL string
}

// listQueryURL builds a list URL from the filter state. url.Values keeps a
// query with & or spaces inside the href and sorts the parameters. Pagination
// links pass a positive page (page one explicitly included, so a previous
// link is never a bare filter URL); tag filter links pass zero to drop the
// page and start at the first page.
func listQueryURL(tagID, q string, page int) string {
	v := url.Values{}
	if page > 0 {
		v.Set("page", strconv.Itoa(page))
	}
	if q != "" {
		v.Set("q", q)
	}
	if tagID != "" {
		v.Set("tag", tagID)
	}
	if len(v) == 0 {
		return "/"
	}
	return "/?" + v.Encode()
}

// parsePage reads ?page=. A value that is not a positive integer is page one:
// a hand-edited URL is answered, not redirected.
func parsePage(raw string) int {
	page, err := strconv.Atoi(raw)
	if err != nil || page < 1 {
		return 1
	}
	return page
}

func (s *Server) handleListPage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.pageUser(w, r)
	if !ok {
		return
	}
	if s.db == nil {
		http.Error(w, "服务还没准备好，稍后重试。", http.StatusServiceUnavailable)
		return
	}
	ctx := r.Context()
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	page := parsePage(r.URL.Query().Get("page"))
	tagParam := strings.TrimSpace(r.URL.Query().Get("tag"))

	// Read the small tag catalog once: it supplies the filter name, the row
	// chips and the public markers. Only the caller's own tags are visible.
	catalog, err := s.db.ListTags(ctx, u.ID, "")
	if err != nil {
		log.Printf("httpapi: list tags: %v", err)
		http.Error(w, "笔记列表加载失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	tagNames := make(map[string]string, len(catalog))
	shared := make(map[string]bool, len(catalog))
	now := time.Now()
	for _, t := range catalog {
		tagNames[t.ID] = t.Name
		shares, shareErr := s.db.ListTagShares(ctx, u.ID, t.ID, now)
		if shareErr != nil {
			log.Printf("httpapi: list tag shares: %v", shareErr)
			continue
		}
		if len(shares) > 0 {
			shared[t.ID] = true
		}
	}

	var activeTag *listTag
	tagMissing := false
	if tagParam != "" {
		if name, exists := tagNames[tagParam]; exists {
			activeTag = &listTag{ID: tagParam, Name: name}
		} else {
			tagMissing = true
		}
	}
	activeTagID := ""
	if activeTag != nil {
		activeTagID = activeTag.ID
	}

	// An unknown or foreign tag behaves like an empty result: its existence
	// in another account is never revealed.
	total := 0
	var notes []store.Note
	if !tagMissing {
		if activeTag != nil {
			total, err = s.db.CountTaggedNotes(ctx, u.ID, q, activeTag.ID)
		} else {
			total, err = s.db.CountNotes(ctx, u.ID, q)
		}
		if err != nil {
			log.Printf("httpapi: count notes: %v", err)
			http.Error(w, "笔记列表加载失败，刷新重试。", http.StatusInternalServerError)
			return
		}
	}
	totalPages := (total + notesPageSize - 1) / notesPageSize
	if totalPages < 1 {
		totalPages = 1
	}
	if page > totalPages {
		page = totalPages
	}
	if !tagMissing {
		if activeTag != nil {
			notes, err = s.db.ListTaggedNotesPage(ctx, u.ID, q, activeTag.ID, notesPageSize, (page-1)*notesPageSize)
		} else {
			notes, err = s.db.ListNotesPage(ctx, u.ID, q, notesPageSize, (page-1)*notesPageSize)
		}
		if err != nil {
			log.Printf("httpapi: list notes: %v", err)
			http.Error(w, "笔记列表加载失败，刷新重试。", http.StatusInternalServerError)
			return
		}
	}
	states, err := s.noteRenderStates(ctx, u.ID)
	if err != nil {
		// The render badge is decoration; a failure there must not hide the
		// list.
		log.Printf("httpapi: render states: %v", err)
		states = map[string]renderState{}
	}

	nonce, err := newNonce()
	if err != nil {
		http.Error(w, "页面渲染失败", http.StatusInternalServerError)
		return
	}

	data := listPageData{
		basePage:   newBasePage(u, "全部笔记 · 笔记", "notes", nonce),
		Query:      q,
		Page:       page,
		TotalPages: totalPages,
		TotalNotes: total,
		ShowPager:  total > 0,
		ActiveTag:  activeTag,
	}
	data.EmptyAll = tagParam == "" && q == "" && len(notes) == 0
	data.NoMatch = !data.EmptyAll && len(notes) == 0
	switch {
	case tagMissing:
		data.NoMatchText = "没有找到这个标签"
	case activeTag != nil && q != "":
		data.NoMatchText = "「" + activeTag.Name + "」下没有匹配「" + q + "」的笔记"
	case activeTag != nil:
		data.NoMatchText = "「" + activeTag.Name + "」下还没有笔记"
	case q != "":
		data.NoMatchText = "没有匹配「" + q + "」的笔记"
	}
	if total > 0 && page > 1 {
		data.PrevURL = listQueryURL(activeTagID, q, page-1)
	}
	if total > 0 && page < totalPages {
		data.NextURL = listQueryURL(activeTagID, q, page+1)
	}
	if activeTag != nil {
		data.ClearTagURL = listQueryURL("", q, 0)
	}

	var current *listGroup
	for _, n := range notes {
		local := n.UpdatedAt.Local()
		key := local.Format("2006-01")
		if current == nil || current.ID != "g-"+key {
			data.Groups = append(data.Groups, listGroup{
				ID:    "g-" + key,
				Label: local.Format("2006") + " 年 " + local.Format("1") + " 月",
			})
			current = &data.Groups[len(data.Groups)-1]
		}
		noteTags := make([]listTag, 0, len(n.TagIDs))
		public := false
		for _, id := range n.TagIDs {
			name, exists := tagNames[id]
			if !exists {
				continue
			}
			noteTags = append(noteTags, listTag{ID: id, Name: name, URL: listQueryURL(id, q, 0)})
			if shared[id] {
				public = true
			}
		}
		current.Notes = append(current.Notes, listNote{
			ID:          n.ID,
			Title:       displayTitle(n.Title),
			Date:        local.Format("01-02"),
			FullTime:    local.Format("2006-01-02 15:04"),
			Datetime:    n.UpdatedAt.UTC().Format(time.RFC3339),
			Status:      renderLabel(n.Revision, states[n.ID]),
			ArtifactURL: "/n/" + n.ID + "/",
			Tags:        noteTags,
			Public:      public,
		})
	}

	writePage(w, http.StatusOK, "list", fmt.Sprintf(appCSP, nonce), data)
}

// ---------- tags ----------

type tagShareRow struct {
	ID            string
	Lifetime      string
	LifetimeLabel string
	CreatedAt     string
	CreatedLabel  string
	ExpiresAt     string
	ExpiresLabel  string
	Long          bool
}

type tagRow struct {
	ID        string
	Name      string
	NoteCount int
	Shares    []tagShareRow
}

type tagsPageData struct {
	basePage
	Query    string
	Tags     []tagRow
	EmptyAll bool
	NoMatch  bool
}

func (s *Server) handleTagsPage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.pageUser(w, r)
	if !ok {
		return
	}
	if s.db == nil {
		http.Error(w, "服务还没准备好，稍后重试。", http.StatusServiceUnavailable)
		return
	}
	ctx := r.Context()
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	tags, err := s.db.ListTags(ctx, u.ID, q)
	if err != nil {
		log.Printf("httpapi: list tags: %v", err)
		http.Error(w, "标签加载失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	nonce, err := newNonce()
	if err != nil {
		http.Error(w, "页面渲染失败", http.StatusInternalServerError)
		return
	}

	now := time.Now()
	data := tagsPageData{
		basePage: newBasePage(u, "标签 · 笔记", "tags", nonce),
		Query:    q,
	}
	for _, t := range tags {
		count, err := s.db.CountTaggedNotes(ctx, u.ID, "", t.ID)
		if err != nil {
			log.Printf("httpapi: count tagged notes: %v", err)
			http.Error(w, "标签加载失败，刷新重试。", http.StatusInternalServerError)
			return
		}
		shares, err := s.db.ListTagShares(ctx, u.ID, t.ID, now)
		if err != nil {
			log.Printf("httpapi: list tag shares: %v", err)
			http.Error(w, "标签加载失败，刷新重试。", http.StatusInternalServerError)
			return
		}
		row := tagRow{ID: t.ID, Name: t.Name, NoteCount: count}
		for _, sh := range shares {
			item := tagShareRow{
				ID:            sh.ID,
				CreatedAt:     sh.CreatedAt.UTC().Format(time.RFC3339),
				CreatedLabel:  "创建于 " + sh.CreatedAt.Local().Format("2006-01-02 15:04"),
				Lifetime:      "30m",
				LifetimeLabel: "30 分钟链接",
			}
			if sh.ExpiresAt == nil {
				item.Lifetime = "long"
				item.LifetimeLabel = "长期链接"
				item.Long = true
				item.ExpiresLabel = "长期有效"
			} else {
				item.ExpiresAt = sh.ExpiresAt.UTC().Format(time.RFC3339)
				item.ExpiresLabel = "有效至 " + sh.ExpiresAt.Local().Format("2006-01-02 15:04")
			}
			row.Shares = append(row.Shares, item)
		}
		data.Tags = append(data.Tags, row)
	}
	data.EmptyAll = q == "" && len(data.Tags) == 0
	data.NoMatch = q != "" && len(data.Tags) == 0
	writePage(w, http.StatusOK, "tags", fmt.Sprintf(appCSP, nonce), data)
}

// displayTitle substitutes the same placeholder the editor uses.
func displayTitle(title string) string {
	if strings.TrimSpace(title) == "" {
		return untitledNote
	}
	return title
}

// ---------- render state ----------

type renderState struct {
	Status   string
	Rendered int
}

// noteRenderStates reads the render columns for one user's notes. store.Note
// does not carry them yet, so this is a scoped read of the index table.
func (s *Server) noteRenderStates(ctx context.Context, userID string) (map[string]renderState, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT id, revision, render_status, rendered_revision FROM notes WHERE user_id = $1", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]renderState)
	for rows.Next() {
		var (
			id       string
			revision int
			status   string
			rendered sql.NullInt64
		)
		if err := rows.Scan(&id, &revision, &status, &rendered); err != nil {
			return nil, err
		}
		state := renderState{Status: status, Rendered: -1}
		if rendered.Valid {
			state.Rendered = int(rendered.Int64)
		}
		out[id] = state
	}
	return out, rows.Err()
}

// noteRenderState reads the render columns for a single note.
func (s *Server) noteRenderState(ctx context.Context, id string, revision int) renderState {
	var (
		status   string
		rendered sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx,
		"SELECT render_status, rendered_revision FROM notes WHERE id = $1", id).Scan(&status, &rendered)
	if err != nil {
		return renderState{Status: "queued", Rendered: -1}
	}
	state := renderState{Status: status, Rendered: -1}
	if rendered.Valid {
		state.Rendered = int(rendered.Int64)
	}
	return state
}

// renderLabel is the badge text: empty means the current revision is rendered
// and the badge hides itself.
func renderLabel(revision int, state renderState) string {
	switch state.Status {
	case "failed":
		return "图表失败"
	case "ready":
		if state.Rendered >= revision {
			return ""
		}
		return "待更新"
	default:
		return "待更新"
	}
}

// ---------- editor ----------

type editorTag struct {
	ID   string
	Name string
}

type editorNote struct {
	ID            string
	Title         string
	Body          string
	Revision      int
	RenderStatus  string
	RenderLabel   string
	ArtifactURL   string
	Tags          []editorTag
	SharedTagIDs  []string
	TagStateJSON  string
	TagBannerText string
}

type editorPageData struct {
	Title          string
	Nonce          string
	Note           editorNote
	UploadExts     string
	UploadMaxMB    int
	UploadAccept   string
	UploadTitle    string
	UploadDisabled bool
}

func (s *Server) handleEditorPage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.pageUser(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !note.ValidULID(id) {
		s.renderNotFound(w, r, u)
		return
	}

	doc, ok := s.readPageNote(w, r, u, id)
	if !ok {
		return
	}

	nonce, err := newNonce()
	if err != nil {
		http.Error(w, "页面渲染失败", http.StatusInternalServerError)
		return
	}

	ctx := r.Context()
	catalog, err := s.db.ListTags(ctx, u.ID, "")
	if err != nil {
		log.Printf("httpapi: list tags: %v", err)
		http.Error(w, "页面渲染失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	names := make(map[string]string, len(catalog))
	for _, t := range catalog {
		names[t.ID] = t.Name
	}
	liveIDs := liveTagIDsFrom(names, doc.Front.TagIDs)
	sharedIDs, err := s.sharedTagIDs(ctx, u.ID, liveIDs, time.Now())
	if err != nil {
		log.Printf("httpapi: shared tag ids: %v", err)
		http.Error(w, "页面渲染失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	sharedSet := make(map[string]bool, len(sharedIDs))
	for _, tagID := range sharedIDs {
		sharedSet[tagID] = true
	}
	editorTags := make([]editorTag, 0, len(liveIDs))
	bannerLabels := make([]string, 0, len(sharedIDs))
	for _, tagID := range liveIDs {
		editorTags = append(editorTags, editorTag{ID: tagID, Name: names[tagID]})
		if sharedSet[tagID] {
			bannerLabels = append(bannerLabels, names[tagID])
		}
	}
	stateJSON, err := json.Marshal(struct {
		TagIDs       []string `json:"tagIds"`
		SharedTagIDs []string `json:"sharedTagIds"`
	}{TagIDs: liveIDs, SharedTagIDs: sharedIDs})
	if err != nil {
		http.Error(w, "页面渲染失败", http.StatusInternalServerError)
		return
	}

	state := s.noteRenderState(ctx, id, doc.Front.Revision)
	title := displayTitle(doc.Front.Title)
	policy := s.uploadPolicy(ctx)
	exts := strings.Join(policy.Extensions, " ")
	uploadTitle := "附件上传已关闭"
	if len(policy.Extensions) > 0 {
		uploadTitle = "上传文件（" + exts + "）"
	}
	writePage(w, http.StatusOK, "editor", fmt.Sprintf(appCSP, nonce), editorPageData{
		Title:          title + " · 笔记",
		Nonce:          nonce,
		UploadExts:     exts,
		UploadMaxMB:    policy.MaxMB(),
		UploadAccept:   policy.Accept(),
		UploadTitle:    uploadTitle,
		UploadDisabled: len(policy.Extensions) == 0,
		Note: editorNote{
			ID:            id,
			Title:         doc.Front.Title,
			Body:          doc.Body,
			Revision:      doc.Front.Revision,
			RenderStatus:  state.Status,
			RenderLabel:   renderLabel(doc.Front.Revision, state),
			ArtifactURL:   "/n/" + id + "/",
			Tags:          editorTags,
			SharedTagIDs:  sharedIDs,
			TagStateJSON:  string(stateJSON),
			TagBannerText: strings.Join(bannerLabels, "、"),
		},
	})
}

// liveTagIDsFrom keeps only ids that exist in the caller's catalog,
// deduplicated and sorted, matching the API's liveTagIDs order.
func liveTagIDsFrom(names map[string]string, ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := names[id]; !ok || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// readPageNote loads a note from disk for a page render. Ownership and the
// soft-delete flag live in the front matter, so both are checked here; the
// JSON API already does the same through resolveNote.
func (s *Server) readPageNote(w http.ResponseWriter, r *http.Request, u auth.User, id string) (note.Doc, bool) {
	if s.db == nil {
		http.Error(w, "服务还没准备好，稍后重试。", http.StatusServiceUnavailable)
		return note.Doc{}, false
	}
	dir, err := note.NoteDir(s.cfg.DataDir, u.ID, id)
	if err != nil {
		s.renderNotFound(w, r, u)
		return note.Doc{}, false
	}
	raw, err := os.ReadFile(filepath.Join(dir, noteFileName))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			s.renderNotFound(w, r, u)
			return note.Doc{}, false
		}
		log.Printf("httpapi: read note %s: %v", id, err)
		http.Error(w, "笔记读取失败，刷新重试。", http.StatusInternalServerError)
		return note.Doc{}, false
	}
	doc, err := note.Parse(raw)
	if err != nil {
		log.Printf("httpapi: parse note %s: %v", id, err)
		http.Error(w, "这份笔记的文件读不出来。", http.StatusInternalServerError)
		return note.Doc{}, false
	}
	if doc.Front.ID != id || doc.Front.Owner != u.ID || doc.Front.DeletedAt != nil {
		s.renderNotFound(w, r, u)
		return note.Doc{}, false
	}
	return doc, true
}

// ---------- trash ----------

type trashRow struct {
	ID       string
	Title    string
	Deleted  string
	Datetime string
}

type trashPageData struct {
	basePage
	Rows []trashRow
}

func (s *Server) handleTrashPage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.pageUser(w, r)
	if !ok {
		return
	}
	if s.db == nil {
		http.Error(w, "服务还没准备好，稍后重试。", http.StatusServiceUnavailable)
		return
	}
	notes, err := s.db.ListDeletedNotes(r.Context(), u.ID)
	if err != nil {
		log.Printf("httpapi: list deleted notes: %v", err)
		http.Error(w, "回收站加载失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	nonce, err := newNonce()
	if err != nil {
		http.Error(w, "页面渲染失败", http.StatusInternalServerError)
		return
	}
	data := trashPageData{basePage: newBasePage(u, "回收站 · 笔记", "trash", nonce)}
	for _, n := range notes {
		deleted := n.UpdatedAt
		if n.DeletedAt != nil {
			deleted = *n.DeletedAt
		}
		local := deleted.Local()
		data.Rows = append(data.Rows, trashRow{
			ID:       n.ID,
			Title:    displayTitle(n.Title),
			Deleted:  local.Format("2006-01-02 15:04"),
			Datetime: deleted.UTC().Format(time.RFC3339),
		})
	}
	writePage(w, http.StatusOK, "trash", fmt.Sprintf(appCSP, nonce), data)
}

// ---------- preview frame ----------

type previewFrameData struct {
	AssetsBase   string
	AssetVersion string
}

func (s *Server) handlePreviewFrame(w http.ResponseWriter, r *http.Request) {
	// The frame renders markdown handed to it by the editor, so it is not a
	// public document: an anonymous visitor has no reason to load it.
	if _, ok := auth.UserFrom(r.Context()); !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	if !requireMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	assetsBase := ""
	if id := r.URL.Query().Get("note"); note.ValidULID(id) {
		// Relative image sources in the rendered markdown are served by the
		// artifact asset route, which already checks ownership.
		assetsBase = "/n/" + id + "/assets/"
	}
	writePage(w, http.StatusOK, "preview-frame", frameCSP, previewFrameData{AssetsBase: assetsBase, AssetVersion: assetVersion()})
}

// ---------- not found ----------

type notFoundPageData struct {
	basePage
}

func (s *Server) handlePageNotFound(w http.ResponseWriter, r *http.Request) {
	// API clients get a JSON 404, never an HTML page or a login redirect.
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeError(w, http.StatusNotFound, "not_found", "接口不存在")
		return
	}
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		http.Redirect(w, r, loginRedirectURL(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}
	s.renderNotFound(w, r, u)
}

func (s *Server) renderNotFound(w http.ResponseWriter, r *http.Request, u auth.User) {
	nonce, err := newNonce()
	if err != nil {
		http.Error(w, "页面渲染失败", http.StatusInternalServerError)
		return
	}
	writePage(w, http.StatusNotFound, "notfound", fmt.Sprintf(appCSP, nonce),
		notFoundPageData{basePage: newBasePage(u, "没有找到 · 笔记", "", nonce)})
}
