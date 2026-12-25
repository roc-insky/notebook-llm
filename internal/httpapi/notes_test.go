package httpapi_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"notebook/internal/note"
	"notebook/internal/store"
)

const (
	noteFileName = "note.md"
	assetsName   = "assets"
	conflictName = "note.conflict-"
)

// noteJSON mirrors the note payload the API returns.
type noteJSON struct {
	ID           string     `json:"id"`
	Title        string     `json:"title"`
	Body         string     `json:"body"`
	Revision     int        `json:"revision"`
	CreatedAt    time.Time  `json:"createdAt"`
	UpdatedAt    time.Time  `json:"updatedAt"`
	DeletedAt    *time.Time `json:"deletedAt"`
	SizeBytes    int64      `json:"sizeBytes"`
	HasMermaid   bool       `json:"hasMermaid"`
	TagIDs       []string   `json:"tagIds"`
	SharedTagIDs []string   `json:"sharedTagIds"`
}

// noteListItem is one entry of GET /api/notes.
type noteListItem struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	UpdatedAt  time.Time `json:"updatedAt"`
	Revision   int       `json:"revision"`
	SizeBytes  int64     `json:"sizeBytes"`
	HasMermaid bool      `json:"hasMermaid"`
	TagIDs     []string  `json:"tagIds"`
}

type noteListJSON struct {
	Items []noteListItem `json:"items"`
}

// conflictBody is the 412 payload: a string error plus the current revision
// and title, so the editor can show the conflict banner without a second GET.
type conflictBody struct {
	Error           string `json:"error"`
	CurrentRevision int    `json:"currentRevision"`
	Title           string `json:"title"`
}

func jsonBody(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return string(b)
}

func decodeJSON[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %T from %q: %v", v, rec.Body.String(), err)
	}
	return v
}

// createNote creates a note through the API and returns the decoded payload.
func (e *testEnv) createNote(u store.User, title, body string) noteJSON {
	e.T.Helper()
	rec := serveAs(e, u, http.MethodPost, "/api/notes", jsonBody(e.T, map[string]any{
		"title": title,
		"body":  body,
	}))
	if rec.Code != http.StatusCreated {
		e.T.Fatalf("create note: %d %s", rec.Code, rec.Body.String())
	}
	return decodeJSON[noteJSON](e.T, rec)
}

func noteDirOf(e *testEnv, u store.User, id string) string {
	e.T.Helper()
	dir, err := note.NoteDir(e.Dir, u.ID, id)
	if err != nil {
		e.T.Fatalf("NoteDir: %v", err)
	}
	return dir
}

func notePathOf(e *testEnv, u store.User, id string) string {
	return filepath.Join(noteDirOf(e, u, id), noteFileName)
}

func readNoteDoc(e *testEnv, u store.User, id string) note.Doc {
	e.T.Helper()
	d, err := note.Read(notePathOf(e, u, id))
	if err != nil {
		e.T.Fatalf("read note %s: %v", id, err)
	}
	return d
}

func readNoteFile(t *testing.T, path string) note.Doc {
	t.Helper()
	d, err := note.Read(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return d
}

// conflictCopies lists the note.conflict-*.md siblings of a note.
func conflictCopies(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var out []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, conflictName) && strings.HasSuffix(name, ".md") {
			out = append(out, filepath.Join(dir, name))
		}
	}
	return out
}

// indexRow is the notes row as SQLite stores it. Tests read it directly so a
// bug in a store accessor cannot hide a bad column.
type indexRow struct {
	UserID     string
	Title      string
	Revision   int
	BodyText   string
	SizeBytes  int64
	HasMermaid bool
	DeletedAt  sql.NullTime
	UpdatedAt  time.Time
}

func readIndexRow(t *testing.T, db *store.DB, id string) indexRow {
	t.Helper()
	var r indexRow
	err := db.QueryRowContext(context.Background(),
		"SELECT user_id, title, revision, body_text, size_bytes, has_mermaid, deleted_at, updated_at "+
			"FROM notes WHERE id = $1", id).
		Scan(&r.UserID, &r.Title, &r.Revision, &r.BodyText, &r.SizeBytes, &r.HasMermaid, &r.DeletedAt, &r.UpdatedAt)
	if err != nil {
		t.Fatalf("read index row %s: %v", id, err)
	}
	return r
}

func countIndexRows(t *testing.T, db *store.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM notes").Scan(&n); err != nil {
		t.Fatalf("count notes: %v", err)
	}
	return n
}

func TestCreateNoteWritesFileAndIndex(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")

	const body = "# 标题\n\n正文 with **markdown**\n"
	rec := serveAs(e, u, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{
		"title": "  KYA 架构  ",
		"body":  body,
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	got := decodeJSON[noteJSON](t, rec)

	if !note.ValidULID(got.ID) {
		t.Fatalf("id %q is not a ULID", got.ID)
	}
	if got.Title != "KYA 架构" {
		t.Fatalf("title = %q, want trimmed %q", got.Title, "KYA 架构")
	}
	if got.Body != body {
		t.Fatalf("body = %q, want %q", got.Body, body)
	}
	if got.Revision != 1 {
		t.Fatalf("revision = %d, want 1", got.Revision)
	}
	if got.SizeBytes != int64(len(body)) {
		t.Fatalf("sizeBytes = %d, want %d", got.SizeBytes, len(body))
	}
	if got.DeletedAt != nil {
		t.Fatal("new note must not be deleted")
	}

	doc := readNoteDoc(e, u, got.ID)
	if doc.Front.ID != got.ID || doc.Front.Owner != u.ID {
		t.Fatalf("front matter id/owner = %q/%q, want %q/%q", doc.Front.ID, doc.Front.Owner, got.ID, u.ID)
	}
	if doc.Front.Title != "KYA 架构" || doc.Front.Revision != 1 {
		t.Fatalf("front matter title/revision = %q/%d", doc.Front.Title, doc.Front.Revision)
	}
	if doc.Front.CreatedAt.IsZero() || doc.Front.UpdatedAt.Before(doc.Front.CreatedAt) {
		t.Fatalf("front matter times = %v/%v", doc.Front.CreatedAt, doc.Front.UpdatedAt)
	}
	if doc.Body != body {
		t.Fatalf("file body = %q, want %q", doc.Body, body)
	}

	row := readIndexRow(t, e.DB, got.ID)
	if row.UserID != u.ID || row.Title != "KYA 架构" || row.Revision != 1 {
		t.Fatalf("index row = %+v", row)
	}
	// body_text is the visible text, not the markdown source: the index is for
	// search, while size_bytes measures the file's body as written.
	if want := "标题\n\n正文 with markdown"; row.BodyText != want || row.SizeBytes != int64(len(body)) {
		t.Fatalf("index row body/size = %q/%d, want %q/%d", row.BodyText, row.SizeBytes, want, len(body))
	}
	if row.HasMermaid || row.DeletedAt.Valid {
		t.Fatalf("index row mermaid/deleted = %v/%v", row.HasMermaid, row.DeletedAt)
	}
}

func TestCreateNoteTitleRules(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")

	// An omitted title gets the default; the spec allows POST {title?}.
	rec := serveAs(e, u, http.MethodPost, "/api/notes", "{}")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create without title: %d %s", rec.Code, rec.Body.String())
	}
	if got := decodeJSON[noteJSON](t, rec); got.Title == "" {
		t.Fatal("create without title must default the title")
	}

	for _, tc := range []struct {
		name  string
		title string
		want  int
	}{
		{"blank", "   ", http.StatusBadRequest},
		{"too long", strings.Repeat("字", 201), http.StatusBadRequest},
		{"max length", strings.Repeat("字", 200), http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := serveAs(e, u, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{"title": tc.title}))
			if rec.Code != tc.want {
				t.Fatalf("create %q: %d %s, want %d", tc.name, rec.Code, rec.Body.String(), tc.want)
			}
			if tc.want == http.StatusBadRequest {
				if code, _ := decodeErrorBody(t, rec); code == "" {
					t.Fatal("400 must use the standard error envelope")
				}
			}
		})
	}
}

func TestCreateNoteRejectsOversizedBody(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")

	body := strings.Repeat("a", note.MaxBodyBytes+1)
	rec := serveAs(e, u, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{"title": "big", "body": body}))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized create: %d %s, want 413", rec.Code, rec.Body.String())
	}
	if code, _ := decodeErrorBody(t, rec); code == "" {
		t.Fatal("413 must use the standard error envelope")
	}
	if n := countIndexRows(t, e.DB); n != 0 {
		t.Fatalf("oversized create wrote %d index rows", n)
	}
}

func TestGetNote(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")
	created := e.createNote(u, "T", "hello")

	rec := serveAs(e, u, http.MethodGet, "/api/notes/"+created.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("get: %d %s", rec.Code, rec.Body.String())
	}
	got := decodeJSON[noteJSON](t, rec)
	if got.ID != created.ID || got.Title != "T" || got.Body != "hello" || got.Revision != 1 {
		t.Fatalf("get payload = %+v", got)
	}

	for _, id := range []string{"01ARZ3NDEKTSV4RRFFQ69G5FAV", "not-a-ulid"} {
		rec := serveAs(e, u, http.MethodGet, "/api/notes/"+id)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("get %q: %d, want 404", id, rec.Code)
		}
	}

	if rec := serve(e, newRequest(e, http.MethodGet, "/api/notes/"+created.ID)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("get without session: %d, want 401", rec.Code)
	}
}

func TestUpdateNoteBumpsRevision(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")
	created := e.createNote(u, "T1", "v1")

	rec := serveAs(e, u, http.MethodPut, "/api/notes/"+created.ID, jsonBody(t, map[string]any{
		"revision": 1,
		"title":    "T2",
		"body":     "v2",
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	if got := decodeJSON[noteJSON](t, rec); got.Revision != 2 {
		t.Fatalf("revision = %d, want 2", got.Revision)
	}

	doc := readNoteDoc(e, u, created.ID)
	if doc.Front.Revision != 2 || doc.Front.Title != "T2" || doc.Body != "v2" {
		t.Fatalf("file after update = %+v body=%q", doc.Front, doc.Body)
	}
	if doc.Front.UpdatedAt.Before(doc.Front.CreatedAt) {
		t.Fatalf("updatedAt %v before createdAt %v", doc.Front.UpdatedAt, doc.Front.CreatedAt)
	}

	row := readIndexRow(t, e.DB, created.ID)
	if row.Revision != 2 || row.Title != "T2" || row.BodyText != "v2" || row.SizeBytes != 2 {
		t.Fatalf("index row after update = %+v", row)
	}

	got := decodeJSON[noteJSON](t, serveAs(e, u, http.MethodGet, "/api/notes/"+created.ID))
	if got.Body != "v2" || got.Title != "T2" || got.Revision != 2 {
		t.Fatalf("get after update = %+v", got)
	}
}

func TestUpdateRequiresRevision(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")
	created := e.createNote(u, "T", "v1")

	rec := serveAs(e, u, http.MethodPut, "/api/notes/"+created.ID, jsonBody(t, map[string]any{"body": "v2"}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("update without revision: %d %s, want 400", rec.Code, rec.Body.String())
	}
	if code, _ := decodeErrorBody(t, rec); code != "revision_required" {
		t.Fatalf("error code = %q, want revision_required", code)
	}
	if doc := readNoteDoc(e, u, created.ID); doc.Body != "v1" || doc.Front.Revision != 1 {
		t.Fatalf("400 must not write: %+v body=%q", doc.Front, doc.Body)
	}
}

func TestSaveRejectsStaleRevisionAndForceKeepsConflictCopy(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")
	created := e.createNote(u, "rev", "rev-1")
	id := created.ID

	if rec := serveAs(e, u, http.MethodPut, "/api/notes/"+id,
		jsonBody(t, map[string]any{"revision": 1, "body": "rev-2"})); rec.Code != http.StatusOK {
		t.Fatalf("first save: %d %s", rec.Code, rec.Body.String())
	}

	rec := serveAs(e, u, http.MethodPut, "/api/notes/"+id,
		jsonBody(t, map[string]any{"revision": 1, "body": "rev-3"}))
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale save: %d %s, want 412", rec.Code, rec.Body.String())
	}
	var conflict conflictBody
	if err := json.Unmarshal(rec.Body.Bytes(), &conflict); err != nil {
		t.Fatalf("decode 412 body %q: %v", rec.Body.String(), err)
	}
	if !strings.Contains(rec.Body.String(), "currentRevision") {
		t.Fatal("body must carry currentRevision")
	}
	if conflict.CurrentRevision != 2 {
		t.Fatalf("currentRevision = %d, want 2", conflict.CurrentRevision)
	}
	if conflict.Title != "rev" {
		t.Fatalf("title = %q, want the current title", conflict.Title)
	}
	if doc := readNoteDoc(e, u, id); doc.Body != "rev-2" || doc.Front.Revision != 2 {
		t.Fatalf("412 must not write: %+v body=%q", doc.Front, doc.Body)
	}
	if copies := conflictCopies(t, noteDirOf(e, u, id)); len(copies) != 0 {
		t.Fatalf("412 without force wrote conflict copies: %v", copies)
	}

	rec = serveAs(e, u, http.MethodPut, "/api/notes/"+id+"?force=1",
		jsonBody(t, map[string]any{"revision": 1, "body": "rev-4"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("force save: %d %s", rec.Code, rec.Body.String())
	}
	if got := decodeJSON[noteJSON](t, rec); got.Revision != 3 {
		t.Fatalf("force revision = %d, want 3", got.Revision)
	}
	if doc := readNoteDoc(e, u, id); doc.Body != "rev-4" || doc.Front.Revision != 3 {
		t.Fatalf("file after force = %+v body=%q", doc.Front, doc.Body)
	}

	copies := conflictCopies(t, noteDirOf(e, u, id))
	if len(copies) != 1 {
		t.Fatalf("conflict copies = %d, want 1 (%v)", len(copies), copies)
	}
	if kept := readNoteFile(t, copies[0]); kept.Body != "rev-2" || kept.Front.Revision != 2 {
		t.Fatalf("conflict copy = %+v body=%q, want the overwritten rev-2", kept.Front, kept.Body)
	}
}

func TestUpdateAcceptsIfMatchConditional(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")
	created := e.createNote(u, "T", "v1")
	id := created.ID

	put := func(ifMatch, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := newRequest(e, http.MethodPut, "/api/notes/"+id, jsonBody(t, map[string]any{"body": body}))
		req.Header.Set("If-Match", ifMatch)
		req.AddCookie(sessionCookieFor(e, u))
		return serve(e, req)
	}

	if rec := put("\"1\"", "v2"); rec.Code != http.StatusOK {
		t.Fatalf("quoted If-Match: %d %s", rec.Code, rec.Body.String())
	}
	if rec := put("1", "v3"); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match: %d %s, want 412", rec.Code, rec.Body.String())
	}
	if rec := put("\"*\"", "v4"); rec.Code != http.StatusOK {
		t.Fatalf("If-Match * must force: %d %s", rec.Code, rec.Body.String())
	}
	if got := decodeJSON[noteJSON](t, put("3", "v5")); got.Revision != 4 {
		t.Fatalf("revision after unquoted If-Match = %d, want 4", got.Revision)
	}
	if copies := conflictCopies(t, noteDirOf(e, u, id)); len(copies) != 1 {
		t.Fatalf("conflict copies = %d, want exactly the If-Match * overwrite", len(copies))
	}
}

func TestUpdateTitleRules(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")
	created := e.createNote(u, "keep", "v1")

	// An omitted title keeps the current one.
	rec := serveAs(e, u, http.MethodPut, "/api/notes/"+created.ID, jsonBody(t, map[string]any{"revision": 1, "body": "v2"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("update without title: %d %s", rec.Code, rec.Body.String())
	}
	if doc := readNoteDoc(e, u, created.ID); doc.Front.Title != "keep" {
		t.Fatalf("title = %q, want the current title", doc.Front.Title)
	}

	for _, tc := range []struct {
		name  string
		title string
		want  int
	}{
		{"blank", "  ", http.StatusBadRequest},
		{"too long", strings.Repeat("字", 201), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := serveAs(e, u, http.MethodPut, "/api/notes/"+created.ID,
				jsonBody(t, map[string]any{"revision": 2, "title": tc.title}))
			if rec.Code != tc.want {
				t.Fatalf("update %q: %d %s, want %d", tc.name, rec.Code, rec.Body.String(), tc.want)
			}
			if doc := readNoteDoc(e, u, created.ID); doc.Front.Revision != 2 {
				t.Fatalf("rejected title must not write: revision %d", doc.Front.Revision)
			}
		})
	}
}

func TestUpdateRejectsOversizedBody(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")
	created := e.createNote(u, "T", "small")

	body := strings.Repeat("a", note.MaxBodyBytes+1)
	rec := serveAs(e, u, http.MethodPut, "/api/notes/"+created.ID,
		jsonBody(t, map[string]any{"revision": 1, "body": body}))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized update: %d %s, want 413", rec.Code, rec.Body.String())
	}
	if doc := readNoteDoc(e, u, created.ID); doc.Body != "small" || doc.Front.Revision != 1 {
		t.Fatalf("413 must not write: %+v body=%q", doc.Front, doc.Body)
	}
}

func TestForkCopiesBodyAndAssets(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")
	src := e.createNote(u, "源笔记", "hello world")

	assetDir := filepath.Join(noteDirOf(e, u, src.ID), assetsName)
	if err := os.MkdirAll(assetDir, 0o700); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3}
	if err := os.WriteFile(filepath.Join(assetDir, "logo.png"), png, 0o600); err != nil {
		t.Fatalf("write asset: %v", err)
	}

	// Fork carries no revision precondition: a stale client can always save a
	// copy of the current content.
	rec := serveAs(e, u, http.MethodPost, "/api/notes/"+src.ID+"/fork")
	if rec.Code != http.StatusCreated {
		t.Fatalf("fork: %d %s", rec.Code, rec.Body.String())
	}
	got := decodeJSON[noteJSON](t, rec)
	if !note.ValidULID(got.ID) || got.ID == src.ID {
		t.Fatalf("fork id = %q, want a fresh ULID", got.ID)
	}
	if got.Title != "源笔记 (副本)" {
		t.Fatalf("fork title = %q, want %q", got.Title, "源笔记 (副本)")
	}
	if got.Body != "hello world" || got.Revision != 1 || got.DeletedAt != nil {
		t.Fatalf("fork payload = %+v", got)
	}

	doc := readNoteDoc(e, u, got.ID)
	if doc.Front.ID != got.ID || doc.Front.Owner != u.ID || doc.Front.Revision != 1 {
		t.Fatalf("forked front matter = %+v", doc.Front)
	}
	if doc.Body != "hello world" {
		t.Fatalf("forked body = %q", doc.Body)
	}

	copied, err := os.ReadFile(filepath.Join(noteDirOf(e, u, got.ID), assetsName, "logo.png"))
	if err != nil {
		t.Fatalf("read forked asset: %v", err)
	}
	if string(copied) != string(png) {
		t.Fatalf("forked asset bytes = %v, want %v", copied, png)
	}

	// The source is untouched.
	if srcDoc := readNoteDoc(e, u, src.ID); srcDoc.Body != "hello world" || srcDoc.Front.Revision != 1 {
		t.Fatalf("source changed by fork: %+v body=%q", srcDoc.Front, srcDoc.Body)
	}
	if row := readIndexRow(t, e.DB, got.ID); row.UserID != u.ID || row.Revision != 1 {
		t.Fatalf("fork index row = %+v", row)
	}
}

func TestOwnershipIsNotFound(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	bob := e.newUser("bob", "pw", "")
	mine := e.createNote(alice, "secret", "alice only")

	requests := []struct{ method, path, body string }{
		{http.MethodGet, "/api/notes/" + mine.ID, ""},
		{http.MethodPut, "/api/notes/" + mine.ID, jsonBody(t, map[string]any{"revision": 1, "body": "hijack"})},
		{http.MethodDelete, "/api/notes/" + mine.ID, ""},
		{http.MethodPost, "/api/notes/" + mine.ID + "/fork", ""},
		{http.MethodPost, "/api/notes/" + mine.ID + "/restore", ""},
	}
	for _, req := range requests {
		rec := serveAs(e, bob, req.method, req.path, req.body)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("bob %s %s: %d %s, want 404", req.method, req.path, rec.Code, rec.Body.String())
		}
	}

	if list := decodeJSON[noteListJSON](t, serveAs(e, bob, http.MethodGet, "/api/notes")); len(list.Items) != 0 {
		t.Fatalf("bob sees %d notes, want 0", len(list.Items))
	}
	if doc := readNoteDoc(e, alice, mine.ID); doc.Body != "alice only" || doc.Front.Revision != 1 {
		t.Fatalf("hijack attempt changed alice's note: %+v body=%q", doc.Front, doc.Body)
	}
}

func TestDeleteIsSoftAndRestore(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")
	created := e.createNote(u, "gone", "body")

	rec := serveAs(e, u, http.MethodDelete, "/api/notes/"+created.ID)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("delete body = %q, want empty", rec.Body.String())
	}

	// The whole directory moves to trash, and the file there describes itself
	// as deleted before it moves.
	doc := readNoteFile(t, filepath.Join(trashDirOf(e, u, created.ID), noteFileName))
	if doc.Front.DeletedAt == nil {
		t.Fatal("soft delete must set deletedAt in the front matter")
	}
	if _, err := os.Stat(noteDirOf(e, u, created.ID)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("live note dir still exists after delete: %v", err)
	}
	if doc.Front.Revision != 2 {
		t.Fatalf("delete revision = %d, want the live rev 1 bumped to 2", doc.Front.Revision)
	}
	if row := readIndexRow(t, e.DB, created.ID); !row.DeletedAt.Valid {
		t.Fatal("soft delete must set notes.deleted_at")
	}
	if list := decodeJSON[noteListJSON](t, serveAs(e, u, http.MethodGet, "/api/notes")); len(list.Items) != 0 {
		t.Fatalf("deleted note listed: %+v", list.Items)
	}

	// Every route except restore treats a trashed note as gone. Restore is the
	// only caller that may resolve it; the others 404 so a deleted note does
	// not leak back into the editor.
	for _, req := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/notes/" + created.ID, ""},
		{http.MethodPut, "/api/notes/" + created.ID, jsonBody(t, map[string]any{"revision": 2, "body": "resurrect"})},
		{http.MethodDelete, "/api/notes/" + created.ID, ""},
		{http.MethodPost, "/api/notes/" + created.ID + "/fork", ""},
	} {
		if rec := serveAs(e, u, req.method, req.path, req.body); rec.Code != http.StatusNotFound {
			t.Fatalf("%s of a deleted note: %d %s, want 404", req.method, rec.Code, rec.Body.String())
		}
	}
	if doc := readNoteFile(t, filepath.Join(trashDirOf(e, u, created.ID), noteFileName)); doc.Body != "body" || doc.Front.Revision != 2 {
		t.Fatalf("rejected routes changed the trashed note: %+v", doc.Front)
	}

	rec = serveAs(e, u, http.MethodPost, "/api/notes/"+created.ID+"/restore")
	if rec.Code != http.StatusCreated {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body.String())
	}
	restored := decodeJSON[noteJSON](t, rec)
	if restored.DeletedAt != nil || restored.Revision != 3 {
		t.Fatalf("restored payload = %+v", restored)
	}
	if doc := readNoteDoc(e, u, created.ID); doc.Front.DeletedAt != nil {
		t.Fatal("restore must clear deletedAt in the front matter")
	}
	if list := decodeJSON[noteListJSON](t, serveAs(e, u, http.MethodGet, "/api/notes")); len(list.Items) != 1 {
		t.Fatalf("restored note not listed: %+v", list.Items)
	}

	rec = serveAs(e, u, http.MethodPost, "/api/notes/"+created.ID+"/restore")
	if rec.Code != http.StatusConflict {
		t.Fatalf("restore of a live note: %d %s, want 409", rec.Code, rec.Body.String())
	}
}

func TestConcurrentUpdateHasExactlyOneWinner(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")
	created := e.createNote(u, "race", "v1")
	cookie := sessionCookieFor(e, u)

	const writers = 24
	bodies := make([]string, writers)
	for i := range bodies {
		bodies[i] = jsonBody(t, map[string]any{"revision": 1, "body": fmt.Sprintf("writer-%d", i)})
	}

	codes := make(chan int, writers)
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := newRequest(e, http.MethodPut, "/api/notes/"+created.ID, bodies[i])
			req.AddCookie(cookie)
			codes <- serve(e, req).Code
		}(i)
	}
	wg.Wait()
	close(codes)

	ok, conflict := 0, 0
	for code := range codes {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusPreconditionFailed:
			conflict++
		default:
			t.Fatalf("concurrent update status %d, want 200 or 412", code)
		}
	}
	if ok != 1 || conflict != writers-1 {
		t.Fatalf("200s=%d 412s=%d, want exactly one winner among %d writers", ok, conflict, writers)
	}
	doc := readNoteDoc(e, u, created.ID)
	if doc.Front.Revision != 2 {
		t.Fatalf("file revision = %d, want the rev 1 save bumped exactly once", doc.Front.Revision)
	}
	if row := readIndexRow(t, e.DB, created.ID); row.Revision != 2 {
		t.Fatalf("index revision = %d, want 2", row.Revision)
	}
}

func TestNonCanonicalIDIsNotFound(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")
	created := e.createNote(u, "case", "body")
	lower := strings.ToLower(created.ID)
	if lower == created.ID {
		t.Skip("generated ULID has no letters to lowercase")
	}

	for _, req := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/notes/" + lower, ""},
		{http.MethodPut, "/api/notes/" + lower, jsonBody(t, map[string]any{"revision": 1, "body": "x"})},
		{http.MethodDelete, "/api/notes/" + lower, ""},
		{http.MethodPost, "/api/notes/" + lower + "/fork", ""},
		{http.MethodPost, "/api/notes/" + lower + "/restore", ""},
	} {
		if rec := serveAs(e, u, req.method, req.path, req.body); rec.Code != http.StatusNotFound {
			t.Fatalf("%s with a lowercase id: %d %s, want 404", req.method, rec.Code, rec.Body.String())
		}
	}
	if doc := readNoteDoc(e, u, created.ID); doc.Front.Revision != 1 || doc.Body != "body" {
		t.Fatalf("lowercase id changed the note: %+v body=%q", doc.Front, doc.Body)
	}
}

func TestForcedOverwritesKeepEveryConflictCopy(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")
	created := e.createNote(u, "T", "v1")

	for i, body := range []string{"v2", "v3"} {
		rec := serveAs(e, u, http.MethodPut, "/api/notes/"+created.ID+"?force=1",
			jsonBody(t, map[string]any{"body": body}))
		if rec.Code != http.StatusOK {
			t.Fatalf("force overwrite %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}

	copies := conflictCopies(t, noteDirOf(e, u, created.ID))
	if len(copies) != 2 {
		t.Fatalf("conflict copies = %d, want 2 (one per forced overwrite): %v", len(copies), copies)
	}
	kept := map[string]bool{}
	for _, path := range copies {
		kept[readNoteFile(t, path).Body] = true
	}
	if !kept["v1"] || !kept["v2"] {
		t.Fatalf("conflict copy bodies = %v, want the replaced v1 and v2", kept)
	}
	if doc := readNoteDoc(e, u, created.ID); doc.Body != "v3" || doc.Front.Revision != 3 {
		t.Fatalf("live note = %q rev %d, want v3 rev 3", doc.Body, doc.Front.Revision)
	}
}

func TestListOrderingSearchAndLimit(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")

	mermaidBody := "body text\n\n```mermaid\ngraph TD;\n```\n"
	percent := e.createNote(u, "100% done", "percent body")
	plain := e.createNote(u, "a_b", "underscore body")
	e.createNote(u, "axb", "plain body")
	diagram := e.createNote(u, "diagram", mermaidBody)

	// Pin every updated_at to the same instant: the tie-break must be
	// deterministic (id DESC), not insertion order by luck.
	if _, err := e.DB.Exec(context.Background(), "UPDATE notes SET updated_at = $1", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("pin updated_at: %v", err)
	}

	rec := serveAs(e, u, http.MethodGet, "/api/notes")
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	list := decodeJSON[noteListJSON](t, rec)
	if len(list.Items) != 4 {
		t.Fatalf("list size = %d, want 4", len(list.Items))
	}
	ids := make([]string, len(list.Items))
	for i, item := range list.Items {
		ids[i] = item.ID
	}
	want := append([]string(nil), ids...)
	sort.Sort(sort.Reverse(sort.StringSlice(want)))
	for i := range ids {
		if ids[i] != want[i] {
			t.Fatalf("list order = %v, want id DESC %v", ids, want)
		}
	}
	for _, item := range list.Items {
		if item.ID == diagram.ID {
			if !item.HasMermaid {
				t.Fatal("hasMermaid must be true for a mermaid fence")
			}
			if item.SizeBytes != int64(len(mermaidBody)) {
				t.Fatalf("sizeBytes = %d, want %d", item.SizeBytes, len(mermaidBody))
			}
			if item.Title != "diagram" || item.Revision != 1 || item.UpdatedAt.IsZero() {
				t.Fatalf("list item = %+v", item)
			}
		}
	}

	for _, tc := range []struct {
		q    string
		want string
	}{
		{"100%", percent.ID}, // % must be literal, not a wildcard
		{"a_b", plain.ID},    // _ must be literal: a_b does not match axb
		{"%", percent.ID},    // a bare % matches only the literal percent
		{"diagram", diagram.ID},
		{"DIAGRAM", diagram.ID}, // search is case-insensitive
	} {
		rec := serveAs(e, u, http.MethodGet, "/api/notes?q="+url.QueryEscape(tc.q))
		got := decodeJSON[noteListJSON](t, rec)
		if len(got.Items) != 1 || got.Items[0].ID != tc.want {
			t.Fatalf("q=%q returned %+v, want only %s", tc.q, got.Items, tc.want)
		}
	}

	// "body" appears in every note body: the OR must cover body_text too.
	if got := decodeJSON[noteListJSON](t, serveAs(e, u, http.MethodGet, "/api/notes?q=body")); len(got.Items) != 4 {
		t.Fatalf("q=body returned %d notes, want 4", len(got.Items))
	}
	// Case-insensitive search must match across both title and body.
	if got := decodeJSON[noteListJSON](t, serveAs(e, u, http.MethodGet, "/api/notes?q=BODY")); len(got.Items) != 4 {
		t.Fatalf("q=BODY returned %d notes, want 4", len(got.Items))
	}
	// An empty q is no filter at all.
	if got := decodeJSON[noteListJSON](t, serveAs(e, u, http.MethodGet, "/api/notes?q=")); len(got.Items) != 4 {
		t.Fatalf("empty q returned %d notes", len(got.Items))
	}

	limited := decodeJSON[noteListJSON](t, serveAs(e, u, http.MethodGet, "/api/notes?limit=2"))
	if len(limited.Items) != 2 || limited.Items[0].ID != want[0] || limited.Items[1].ID != want[1] {
		t.Fatalf("limited list = %+v", limited.Items)
	}
}

func TestNoteRoutesRejectWrongMethod(t *testing.T) {
	e := newTestServer(t)
	u := e.newUser("alice", "pw", "")
	created := e.createNote(u, "T", "v1")

	for _, tc := range []struct {
		method    string
		path      string
		wantAllow string
	}{
		{http.MethodPut, "/api/notes", "GET, POST"},
		{http.MethodPatch, "/api/notes/" + created.ID, "GET, PUT, DELETE"},
		{http.MethodGet, "/api/notes/" + created.ID + "/fork", "POST"},
	} {
		rec := serveAs(e, u, tc.method, tc.path)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: %d, want 405", tc.method, tc.path, rec.Code)
		}
		if got := rec.Header().Get("Allow"); got != tc.wantAllow {
			t.Fatalf("%s %s: Allow = %q, want %q", tc.method, tc.path, got, tc.wantAllow)
		}
	}
}
