package httpapi_test

// Asset upload, physical trash and restore. These tests drive the HTTP surface
// only; they read note.md and the note directory directly to prove that the
// filesystem, not the index, is what moved.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"notebook/internal/note"
	"notebook/internal/store"
)

// uploadPart is one file part of a multipart upload. An empty contentType uses
// multipart.Writer.CreateFormFile (application/octet-stream), which is what a
// browser sends when it has no opinion.
type uploadPart struct {
	field       string
	filename    string
	contentType string
	data        []byte
}

// newUploadRequest builds a multipart/form-data POST to the asset route.
func newUploadRequest(e *testEnv, noteID string, parts ...uploadPart) *http.Request {
	e.T.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, part := range parts {
		field := part.field
		if field == "" {
			field = "file"
		}
		var (
			w   io.Writer
			err error
		)
		if part.contentType == "" {
			w, err = mw.CreateFormFile(field, part.filename)
		} else {
			h := make(textproto.MIMEHeader)
			h.Set("Content-Disposition", `form-data; name="`+field+`"; filename="`+multipartQuote(part.filename)+`"`)
			h.Set("Content-Type", part.contentType)
			w, err = mw.CreatePart(h)
		}
		if err != nil {
			e.T.Fatalf("create multipart part: %v", err)
		}
		if _, err := w.Write(part.data); err != nil {
			e.T.Fatalf("write multipart part: %v", err)
		}
	}
	if err := mw.Close(); err != nil {
		e.T.Fatalf("close multipart writer: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/notes/"+noteID+"/assets", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func multipartQuote(s string) string {
	return strings.NewReplacer(`\\`, ``, `"`, `\"`).Replace(s)
}

// uploadAs posts one file as u.
func uploadAs(e *testEnv, u store.User, noteID string, parts ...uploadPart) *httptest.ResponseRecorder {
	e.T.Helper()
	req := newUploadRequest(e, noteID, parts...)
	req.AddCookie(sessionCookieFor(e, u))
	return serve(e, req)
}

// uploadJSON is the asset response.
type uploadJSON struct {
	Name         string `json:"name"`
	Filename     string `json:"filename"`
	Markdown     string `json:"markdown"`
	LinkMarkdown string `json:"linkMarkdown"`
	URL          string `json:"url"`
	SizeBytes    int64  `json:"sizeBytes"`
	Type         string `json:"type"`
}

// assetHashPrefix is the content address the stored name starts with.
func assetHashPrefix(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:16]
}

// trashDirOf is where a deleted note's whole directory must live.
func trashDirOf(e *testEnv, u store.User, id string) string {
	return filepath.Join(e.Dir, "trash", u.ID, id)
}

// readDirNames returns the names in dir, or nil when it does not exist.
func readDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read dir %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestUploadSniffsTypeAndRejectsSvg(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")

	// SVG is a script container; its name and the client's opinion about it do
	// not matter, the sniffed type does.
	svg := uploadAs(e, alice, n.ID, uploadPart{filename: "x.png", data: []byte("<svg onload=alert(1)>")})
	if svg.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("svg upload = %d %s, want 415", svg.Code, svg.Body.String())
	}

	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "../../evil.png", data: pngMagic})
	if rec.Code != http.StatusOK {
		t.Fatalf("png upload = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "..") {
		t.Fatalf("response kept traversal: %s", rec.Body.String())
	}
	got := decodeJSON[uploadJSON](t, rec)
	wantName := assetHashPrefix(pngMagic) + "-evil.png"
	if got.Name != wantName {
		t.Fatalf("name = %q, want %q", got.Name, wantName)
	}
	if got.Markdown != "![](assets/"+wantName+")" {
		t.Fatalf("markdown = %q", got.Markdown)
	}
	if got.Filename != "evil.png" {
		t.Fatalf("filename = %q, want evil.png", got.Filename)
	}
	if want := "[evil.png](assets/" + wantName + ")"; got.LinkMarkdown != want {
		t.Fatalf("linkMarkdown = %q, want %q", got.LinkMarkdown, want)
	}
	if got.URL != "/n/"+n.ID+"/assets/"+wantName {
		t.Fatalf("url = %q", got.URL)
	}

	// The file landed inside the note's own assets directory with the
	// note-tree modes.
	assetsDir := filepath.Join(noteDirOf(e, alice, n.ID), assetsName)
	if info, err := os.Stat(assetsDir); err != nil || !info.IsDir() {
		t.Fatalf("assets dir: %v", err)
	} else if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("assets dir mode = %o, want 700", perm)
	}
	stored, err := os.ReadFile(filepath.Join(assetsDir, wantName))
	if err != nil {
		t.Fatalf("read stored asset: %v", err)
	}
	if !bytes.Equal(stored, pngMagic) {
		t.Fatalf("stored bytes = %q, want %q", stored, pngMagic)
	}
}

func TestUploadRejectsOversizedFile(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")
	configureUploads(t, e, admin, "png pdf", "1")

	oversized := make([]byte, 1<<20+1)
	copy(oversized, pngMagic)
	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "big.png", data: oversized})
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload = %d %s, want 413", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "asset_too_large") || !strings.Contains(rec.Body.String(), "1 MB") {
		t.Fatalf("oversized upload body = %s, want asset_too_large and 1 MB", rec.Body.String())
	}
	if names := readDirNames(t, filepath.Join(noteDirOf(e, alice, n.ID), assetsName)); len(names) != 0 {
		t.Fatalf("oversized upload left files behind: %v", names)
	}

	// Exactly the configured limit is allowed: the cap is on the file, not on
	// the multipart framing around it.
	limit := make([]byte, 1<<20)
	copy(limit, pngMagic)
	if rec := uploadAs(e, alice, n.ID, uploadPart{filename: "limit.png", data: limit}); rec.Code != http.StatusOK {
		t.Fatalf("1 MB upload = %d %s, want 200", rec.Code, rec.Body.String())
	}
}

func TestUploadRejectsClientContentTypeLies(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")

	html := []byte("<html><body><script>alert(1)</script></body></html>")
	// A .png name and a client-declared image/png do not make HTML an image.
	rec := uploadAs(e, alice, n.ID, uploadPart{
		filename:    "evil.png",
		contentType: "image/png",
		data:        html,
	})
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("html-as-png upload = %d %s, want 415", rec.Code, rec.Body.String())
	}
	if names := readDirNames(t, filepath.Join(noteDirOf(e, alice, n.ID), assetsName)); len(names) != 0 {
		t.Fatalf("rejected upload left files behind: %v", names)
	}

	// The extension comes from the sniffed type, never from the original name.
	gif := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	rec = uploadAs(e, alice, n.ID, uploadPart{filename: "photo.png", data: gif})
	if rec.Code != http.StatusOK {
		t.Fatalf("gif upload = %d %s, want 200", rec.Code, rec.Body.String())
	}
	got := decodeJSON[uploadJSON](t, rec)
	if want := assetHashPrefix(gif) + "-photo.gif"; got.Name != want {
		t.Fatalf("sniffed name = %q, want %q", got.Name, want)
	}
	if got.Filename != "photo.png" {
		t.Fatalf("filename = %q, want photo.png", got.Filename)
	}
	if want := "[photo.png](assets/" + got.Name + ")"; got.LinkMarkdown != want {
		t.Fatalf("linkMarkdown = %q, want %q", got.LinkMarkdown, want)
	}
	if want := "![](assets/" + got.Name + ")"; got.Markdown != want {
		t.Fatalf("markdown = %q, want %q", got.Markdown, want)
	}
	if got.Type != "image/gif" {
		t.Fatalf("type = %q, want image/gif", got.Type)
	}
}

func TestUploadIsContentAddressed(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")

	first := uploadAs(e, alice, n.ID, uploadPart{filename: "pic.png", data: pngMagic})
	second := uploadAs(e, alice, n.ID, uploadPart{filename: "pic.png", data: pngMagic})
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("identical uploads = %d, %d, want 200, 200", first.Code, second.Code)
	}
	a := decodeJSON[uploadJSON](t, first)
	b := decodeJSON[uploadJSON](t, second)
	if a.Name != b.Name {
		t.Fatalf("same content produced %q then %q", a.Name, b.Name)
	}
	if a.Filename != "pic.png" || a.LinkMarkdown != "[pic.png](assets/"+a.Name+")" {
		t.Fatalf("payload = %+v", a)
	}
	if b.Filename != "pic.png" || b.LinkMarkdown != "[pic.png](assets/"+b.Name+")" {
		t.Fatalf("payload = %+v", b)
	}
	if names := readDirNames(t, filepath.Join(noteDirOf(e, alice, n.ID), assetsName)); len(names) != 1 {
		t.Fatalf("assets dir = %v, want exactly one file", names)
	}
}

func TestUploadRequiresLiveOwnedNote(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	bob := e.newUser("bob", "pw", "")
	n := e.createNote(alice, "assets", "body")
	part := uploadPart{filename: "pic.png", data: pngMagic}

	if rec := uploadAs(e, bob, n.ID, part); rec.Code != http.StatusNotFound {
		t.Fatalf("bob upload = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if rec := uploadAs(e, alice, note.NewID(), part); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown note upload = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if rec := uploadAs(e, alice, strings.ToLower(n.ID), part); rec.Code != http.StatusNotFound {
		t.Fatalf("lowercase id upload = %d %s, want 404", rec.Code, rec.Body.String())
	}
	req := newUploadRequest(e, n.ID, part)
	if rec := serve(e, req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous upload = %d %s, want 401", rec.Code, rec.Body.String())
	}
	if rec := serveAs(e, alice, http.MethodGet, "/api/notes/"+n.ID+"/assets"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET assets = %d, want 405", rec.Code)
	}

	// A trashed note takes no uploads: its directory is not even there.
	if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+n.ID); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	if rec := uploadAs(e, alice, n.ID, part); rec.Code != http.StatusNotFound {
		t.Fatalf("upload after delete = %d %s, want 404", rec.Code, rec.Body.String())
	}
}

func TestUploadRefusesSymlinkedAssetsDir(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")

	outside := t.TempDir()
	assetsDir := filepath.Join(noteDirOf(e, alice, n.ID), assetsName)
	if err := os.RemoveAll(assetsDir); err != nil {
		t.Fatalf("clear assets: %v", err)
	}
	if err := os.Symlink(outside, assetsDir); err != nil {
		t.Fatalf("symlink assets: %v", err)
	}

	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "pic.png", data: pngMagic})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("upload through symlinked assets = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if names := readDirNames(t, outside); len(names) != 0 {
		t.Fatalf("upload escaped into %s: %v", outside, names)
	}
}

func TestUploadRejectsMultipleFiles(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")

	rec := uploadAs(e, alice, n.ID,
		uploadPart{filename: "one.png", data: pngMagic},
		uploadPart{filename: "two.png", data: pngMagic},
	)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("two files = %d %s, want 400", rec.Code, rec.Body.String())
	}
}

func TestDeleteMovesNoteDirToTrash(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "gone", "body")
	up := uploadAs(e, alice, n.ID, uploadPart{filename: "pic.png", data: pngMagic})
	if up.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", up.Code, up.Body.String())
	}
	assetName := decodeJSON[uploadJSON](t, up).Name

	if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+n.ID); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}

	live := noteDirOf(e, alice, n.ID)
	if names := readDirNames(t, live); names != nil {
		t.Fatalf("live note dir still exists: %v", names)
	}
	trash := trashDirOf(e, alice, n.ID)
	doc := readNoteFile(t, filepath.Join(trash, noteFileName))
	if doc.Front.DeletedAt == nil {
		t.Fatal("front matter in trash must carry deletedAt")
	}
	if doc.Front.Revision != 2 {
		t.Fatalf("trashed revision = %d, want 2", doc.Front.Revision)
	}
	if _, err := os.Stat(filepath.Join(trash, assetsName, assetName)); err != nil {
		t.Fatalf("the whole directory must move, assets included: %v", err)
	}
	if row := readIndexRow(t, e.DB, n.ID); !row.DeletedAt.Valid {
		t.Fatal("delete must set notes.deleted_at")
	}
	if rec := serveAs(e, alice, http.MethodGet, "/api/notes/"+n.ID); rec.Code != http.StatusNotFound {
		t.Fatalf("trashed GET = %d, want 404", rec.Code)
	}
}

func TestRestoreMovesNoteDirBack(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "back", "body")
	up := uploadAs(e, alice, n.ID, uploadPart{filename: "pic.png", data: pngMagic})
	if up.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", up.Code, up.Body.String())
	}
	assetName := decodeJSON[uploadJSON](t, up).Name

	if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+n.ID); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}

	rec := serveAs(e, alice, http.MethodPost, "/api/notes/"+n.ID+"/restore")
	if rec.Code != http.StatusCreated {
		t.Fatalf("restore = %d %s, want 201", rec.Code, rec.Body.String())
	}
	restored := decodeJSON[noteJSON](t, rec)
	if restored.DeletedAt != nil || restored.Revision != 3 {
		t.Fatalf("restored payload = %+v", restored)
	}

	if names := readDirNames(t, trashDirOf(e, alice, n.ID)); names != nil {
		t.Fatalf("trash dir still exists: %v", names)
	}
	live := noteDirOf(e, alice, n.ID)
	doc := readNoteFile(t, filepath.Join(live, noteFileName))
	if doc.Front.DeletedAt != nil {
		t.Fatal("restore must clear deletedAt in the front matter")
	}
	if doc.Body != "body" {
		t.Fatalf("restored body = %q", doc.Body)
	}
	if _, err := os.Stat(filepath.Join(live, assetsName, assetName)); err != nil {
		t.Fatalf("restore must bring assets back: %v", err)
	}
	if row := readIndexRow(t, e.DB, n.ID); row.DeletedAt.Valid {
		t.Fatal("restore must clear notes.deleted_at")
	}
	if rec := serveAs(e, alice, http.MethodGet, "/api/notes/"+n.ID); rec.Code != http.StatusOK {
		t.Fatalf("restored GET = %d %s, want 200", rec.Code, rec.Body.String())
	}
}

func TestRestoreConflictsWithExistingLiveDir(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "conflict", "body")

	if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+n.ID); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	// Something now occupies the live path with a note.md of its own. Restore
	// must never merge into a real live note.
	live := noteDirOf(e, alice, n.ID)
	if err := os.MkdirAll(live, 0o700); err != nil {
		t.Fatalf("recreate live dir: %v", err)
	}
	now := time.Now().UTC()
	conflict := note.Doc{
		Front: note.Front{
			ID: n.ID, Title: "conflict", Owner: alice.ID,
			CreatedAt: now, UpdatedAt: now, Revision: 4,
		},
		Body: "a newer live copy",
	}
	if _, err := note.WriteAtomic(filepath.Join(live, noteFileName), conflict); err != nil {
		t.Fatalf("write live note: %v", err)
	}
	rec := serveAs(e, alice, http.MethodPost, "/api/notes/"+n.ID+"/restore")
	if rec.Code != http.StatusConflict {
		t.Fatalf("restore onto existing dir = %d %s, want 409", rec.Code, rec.Body.String())
	}
	// The trashed copy is untouched.
	if doc := readNoteFile(t, filepath.Join(trashDirOf(e, alice, n.ID), noteFileName)); doc.Front.DeletedAt == nil {
		t.Fatal("failed restore damaged the trashed note")
	}
}

func TestRestoreRemovesOrphanLiveDirWithoutNote(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "orphan", "body")
	if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+n.ID); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	// A render that raced the delete can leave this behind: index.html and no
	// note.md. It is not a live note, so it must not block the restore forever.
	live := noteDirOf(e, alice, n.ID)
	if err := os.MkdirAll(live, 0o700); err != nil {
		t.Fatalf("recreate live dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(live, "index.html"), []byte("stale"), 0o600); err != nil {
		t.Fatalf("write orphan artifact: %v", err)
	}

	rec := serveAs(e, alice, http.MethodPost, "/api/notes/"+n.ID+"/restore")
	if rec.Code != http.StatusCreated {
		t.Fatalf("restore over orphan dir = %d %s, want 201", rec.Code, rec.Body.String())
	}
	if doc := readNoteFile(t, filepath.Join(live, noteFileName)); doc.Front.DeletedAt != nil {
		t.Fatal("restore must clear deletedAt in the front matter")
	}
	if _, err := os.Stat(filepath.Join(live, "index.html")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan artifact survived the restore: %v", err)
	}
}

func TestRestoreDBOnlyDeletedNote(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")

	// Case 1: the front matter and the row are marked deleted but the physical
	// move never happened (crash, disk failure). The directory is still live.
	crashed := e.createNote(alice, "crash", "body")
	if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+crashed.ID); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	// Undo the move, keeping the deletedAt written in note.md and the row.
	if err := os.Rename(trashDirOf(e, alice, crashed.ID), noteDirOf(e, alice, crashed.ID)); err != nil {
		t.Fatalf("put crashed note back: %v", err)
	}
	rec := serveAs(e, alice, http.MethodPost, "/api/notes/"+crashed.ID+"/restore")
	if rec.Code != http.StatusCreated {
		t.Fatalf("restore of deleted-in-place note = %d %s, want 201", rec.Code, rec.Body.String())
	}
	if doc := readNoteDoc(e, alice, crashed.ID); doc.Front.DeletedAt != nil {
		t.Fatal("restore must clear deletedAt on a deleted-in-place note")
	}
	if row := readIndexRow(t, e.DB, crashed.ID); row.DeletedAt.Valid {
		t.Fatal("restore must clear notes.deleted_at")
	}

	// Case 2: only the index says deleted; note.md was never touched. Restore
	// still clears the flag instead of refusing the note as live.
	dbOnly := e.createNote(alice, "db-only", "body")
	now := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := e.DB.Exec(context.Background(), "UPDATE notes SET deleted_at = $1 WHERE id = $2", now, dbOnly.ID); err != nil {
		t.Fatalf("mark db-only deleted: %v", err)
	}
	rec = serveAs(e, alice, http.MethodPost, "/api/notes/"+dbOnly.ID+"/restore")
	if rec.Code != http.StatusCreated {
		t.Fatalf("restore of db-only-deleted note = %d %s, want 201", rec.Code, rec.Body.String())
	}
	if row := readIndexRow(t, e.DB, dbOnly.ID); row.DeletedAt.Valid {
		t.Fatal("db-only restore must clear notes.deleted_at")
	}
	if rec := serveAs(e, alice, http.MethodGet, "/api/notes/"+dbOnly.ID); rec.Code != http.StatusOK {
		t.Fatalf("db-only restored GET = %d, want 200", rec.Code)
	}
}

func TestTrashListIsOwnerScoped(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	bob := e.newUser("bob", "pw", "")

	older := e.createNote(alice, "older", "a")
	newer := e.createNote(alice, "newer", "b")
	mine := e.createNote(bob, "bobs", "c")
	for _, n := range []struct {
		user store.User
		id   string
	}{
		{alice, older.ID},
		{alice, newer.ID},
		{bob, mine.ID},
	} {
		if rec := serveAs(e, n.user, http.MethodDelete, "/api/notes/"+n.id); rec.Code != http.StatusNoContent {
			t.Fatalf("delete %s = %d %s", n.id, rec.Code, rec.Body.String())
		}
	}
	// Make the ordering explicit: older was touched a day earlier.
	if _, err := e.DB.Exec(context.Background(), "UPDATE notes SET updated_at = $1 WHERE id = $2",
		time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), older.ID); err != nil {
		t.Fatalf("backdate older note: %v", err)
	}
	if _, err := e.DB.Exec(context.Background(), "UPDATE notes SET updated_at = $1 WHERE id = $2",
		time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC), newer.ID); err != nil {
		t.Fatalf("backdate newer note: %v", err)
	}

	type trashItem struct {
		ID        string  `json:"id"`
		Title     string  `json:"title"`
		DeletedAt *string `json:"deletedAt"`
		Revision  int     `json:"revision"`
	}
	type trashList struct {
		Items []trashItem `json:"items"`
	}

	rec := serveAs(e, alice, http.MethodGet, "/api/trash")
	if rec.Code != http.StatusOK {
		t.Fatalf("trash = %d %s", rec.Code, rec.Body.String())
	}
	list := decodeJSON[trashList](t, rec)
	if len(list.Items) != 2 {
		t.Fatalf("alice trash = %+v, want her 2 notes", list.Items)
	}
	if list.Items[0].ID != newer.ID || list.Items[1].ID != older.ID {
		t.Fatalf("trash order = %q, %q, want newest first (%q, %q)",
			list.Items[0].ID, list.Items[1].ID, newer.ID, older.ID)
	}
	for _, item := range list.Items {
		if item.DeletedAt == nil {
			t.Fatalf("trash item %q has no deletedAt", item.ID)
		}
		if item.Revision != 2 {
			t.Fatalf("trash item %q revision = %d, want 2", item.ID, item.Revision)
		}
	}
	if list.Items[0].Title != "newer" {
		t.Fatalf("trash title = %q", list.Items[0].Title)
	}

	bobList := decodeJSON[trashList](t, serveAs(e, bob, http.MethodGet, "/api/trash"))
	if len(bobList.Items) != 1 || bobList.Items[0].ID != mine.ID {
		t.Fatalf("bob trash = %+v, want only %q", bobList.Items, mine.ID)
	}

	if rec := serve(e, newRequest(e, http.MethodGet, "/api/trash")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous trash = %d, want 401", rec.Code)
	}
	if rec := serveAs(e, alice, http.MethodPost, "/api/trash"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST trash = %d, want 405", rec.Code)
	}
}

// TestRestoreRefusesLiveDirWithAssetsButNoNote is the review's Important: the
// orphan cleanup must not os.RemoveAll a live directory that still holds
// something irreplaceable. A note.md lost to a manual rm or a half-finished
// copy leaves assets/ behind, and those images have no copy in the trash, so
// restore must refuse (409) rather than delete the only copy.
func TestRestoreRefusesLiveDirWithAssetsButNoNote(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets survive", "body")
	if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+n.ID); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	live := noteDirOf(e, alice, n.ID)
	if err := os.MkdirAll(filepath.Join(live, "assets"), 0o700); err != nil {
		t.Fatalf("recreate live assets dir: %v", err)
	}
	photo := filepath.Join(live, "assets", "photo.png")
	if err := os.WriteFile(photo, []byte("not really a png"), 0o600); err != nil {
		t.Fatalf("write live asset: %v", err)
	}

	rec := serveAs(e, alice, http.MethodPost, "/api/notes/"+n.ID+"/restore")
	if rec.Code != http.StatusConflict {
		t.Fatalf("restore over assets-only live dir = %d %s, want 409", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(photo); err != nil {
		t.Fatalf("restore deleted the only copy of an asset: %v", err)
	}
	// The trashed copy is untouched too, so nothing was lost either way.
	if _, err := os.Stat(filepath.Join(trashDirOf(e, alice, n.ID), noteFileName)); err != nil {
		t.Fatalf("trash copy disappeared: %v", err)
	}
}
