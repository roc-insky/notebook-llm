package httpapi_test

// Artifact tests: /n/{id} (the redirect), /n/{id}/ (the page) and
// /n/{id}/assets/... (what the page references).
//
// The tests drive the full middleware stack through serveAs, exactly like a
// browser would, so a route registered without auth would fail here.

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"notebook/internal/note"
	"notebook/internal/store"
)

// artifactCSPHeader is the response policy the page route must send. It repeats
// what the page's meta tag says but adds frame-ancestors, which browsers ignore
// in a meta tag and only enforce from a header.
const artifactCSPHeader = "default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; " +
	"base-uri 'none'; object-src 'none'; form-action 'none'; frame-ancestors 'none'"

// artifactPath is the page URL. The trailing slash is part of the route: the
// page references its assets relatively.
func artifactPath(id string) string { return "/n/" + id + "/" }

// writePageFile writes a finished index.html into the note directory, the way
// the render pipeline does on a successful render.
func writePageFile(e *testEnv, u store.User, id, html string) {
	e.T.Helper()
	if err := os.WriteFile(filepath.Join(noteDirOf(e, u, id), "index.html"), []byte(html), 0o600); err != nil {
		e.T.Fatalf("write index.html: %v", err)
	}
}

// writeAssetFile writes one file under the note's assets directory.
func writeAssetFile(e *testEnv, u store.User, id, name string, data []byte) string {
	e.T.Helper()
	path := filepath.Join(noteDirOf(e, u, id), assetsName, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		e.T.Fatalf("mkdir assets: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		e.T.Fatalf("write asset %s: %v", name, err)
	}
	return path
}

// pngMagic is a PNG signature; the route never decodes images, so a signature
// is enough to prove bytes and content type survive the trip.
var pngMagic = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")

func assertArtifactHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	for header, want := range map[string]string{
		"Content-Type":            "text/html; charset=utf-8",
		"X-Content-Type-Options":  "nosniff",
		"Cache-Control":           "no-cache",
		"Content-Security-Policy": artifactCSPHeader,
	} {
		if got := rec.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
}

// assertNoEscape requires target to end in 404 — possibly after the mux's own
// path-cleaning redirect — and never to contain secret.
func assertNoEscape(t *testing.T, e *testEnv, u store.User, target, secret string) {
	t.Helper()
	rec := serveAs(e, u, http.MethodGet, target)
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("GET %s leaked the note body: %q", target, rec.Body.String())
	}
	if rec.Code == http.StatusNotFound {
		return
	}
	// The mux cleans dot-dot itself before routing, with a 307 that lands on the
	// path the traversal was trying to reach (for example /n/{id}/note.md). Follow
	// it exactly once: whatever the redirect advertises must not be servable.
	if rec.Code >= 300 && rec.Code < 400 {
		loc := rec.Header().Get("Location")
		if loc == "" {
			t.Fatalf("GET %s: %d without Location", target, rec.Code)
		}
		next := serveAs(e, u, http.MethodGet, loc)
		if next.Code != http.StatusNotFound {
			t.Fatalf("GET %s -> %s: %d %s, want 404", target, loc, next.Code, next.Body.String())
		}
		if strings.Contains(next.Body.String(), secret) {
			t.Fatalf("GET %s -> %s leaked the note body", target, loc)
		}
		return
	}
	t.Fatalf("GET %s: %d %s, want 404 (or a redirect to one)", target, rec.Code, rec.Body.String())
}

// TestArtifactRequiresOwnerAndTrailingSlash is the brief's test: another user is
// a 404, a missing slash is a 301, the owner gets the page.
func TestArtifactRequiresOwnerAndTrailingSlash(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	bob := e.newUser("bob", "pw", "")
	n := e.createNote(alice, "alice page", "body")
	writeAssetFile(e, alice, n.ID, "pic.png", pngMagic)

	if rec := serveAs(e, bob, http.MethodGet, artifactPath(n.ID)); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-user got %d %s, want 404", rec.Code, rec.Body.String())
	}
	if rec := serveAs(e, bob, http.MethodGet, artifactPath(n.ID)+"assets/pic.png"); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-user asset got %d %s, want 404", rec.Code, rec.Body.String())
	}
	rec := serveAs(e, alice, http.MethodGet, "/n/"+n.ID)
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("no-slash got %d %s, want 301", rec.Code, rec.Body.String())
	}
	if loc, want := rec.Header().Get("Location"), artifactPath(n.ID); loc != want {
		t.Fatalf("Location = %q, want %q", loc, want)
	}
	if rec := serveAs(e, alice, http.MethodGet, artifactPath(n.ID)); rec.Code != http.StatusOK {
		t.Fatalf("owner got %d %s, want 200", rec.Code, rec.Body.String())
	}
}

// TestArtifactRedirectPreservesQuery pins the two properties of the redirect:
// the query string survives, and the redirect itself does not become an oracle
// for notes the caller cannot open.
func TestArtifactRedirectPreservesQuery(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	bob := e.newUser("bob", "pw", "")
	n := e.createNote(alice, "redirect", "body")

	rec := serveAs(e, alice, http.MethodGet, "/n/"+n.ID+"?q=1&sort=asc")
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("no-slash with query got %d, want 301", rec.Code)
	}
	if loc, want := rec.Header().Get("Location"), artifactPath(n.ID)+"?q=1&sort=asc"; loc != want {
		t.Fatalf("Location = %q, want %q", loc, want)
	}
	if rec := serveAs(e, bob, http.MethodGet, "/n/"+n.ID); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-user redirect got %d, want 404", rec.Code)
	}
}

// TestArtifactAnonymousIsUnauthorized documents the choice the task left open:
// the artifact routes answer 401 like every other authenticated route in the
// application. There is no login page to redirect to yet (the shell is still a
// placeholder), and a JSON 401 is what the rest of the surface does.
func TestArtifactAnonymousIsUnauthorized(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "anonymous", "body")
	writeAssetFile(e, alice, n.ID, "pic.png", pngMagic)

	for _, target := range []string{
		"/n/" + n.ID,
		artifactPath(n.ID),
		artifactPath(n.ID) + "assets/pic.png",
	} {
		rec := serve(e, newRequest(e, http.MethodGet, target))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous GET %s: %d %s, want 401", target, rec.Code, rec.Body.String())
		}
		if code, _ := decodeErrorBody(t, rec); code != "unauthorized" {
			t.Fatalf("anonymous GET %s: code = %q, want unauthorized", target, code)
		}
	}
}

// TestArtifactTrashedIsNotFound: a note in the trash is gone for every artifact
// route, page and assets alike.
func TestArtifactTrashedIsNotFound(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "trashed", "body")
	writePageFile(e, alice, n.ID, "<!doctype html><p>rendered</p>")
	writeAssetFile(e, alice, n.ID, "pic.png", pngMagic)

	if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+n.ID); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	for _, target := range []string{
		"/n/" + n.ID,
		artifactPath(n.ID),
		artifactPath(n.ID) + "assets/pic.png",
	} {
		if rec := serveAs(e, alice, http.MethodGet, target); rec.Code != http.StatusNotFound {
			t.Fatalf("trashed GET %s: %d %s, want 404", target, rec.Code, rec.Body.String())
		}
	}
}

// TestArtifactPlaceholderWhileIndexMissing: Task 8's artifact does not exist
// yet, so a fresh note must show the "still rendering" page instead of a 404.
func TestArtifactPlaceholderWhileIndexMissing(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "正在渲染的笔记", "body")

	rec := serveAs(e, alice, http.MethodGet, artifactPath(n.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("placeholder: %d %s, want 200", rec.Code, rec.Body.String())
	}
	assertArtifactHeaders(t, rec)
	body := rec.Body.String()
	for _, want := range []string{
		"正在渲染的笔记",
		"正文生成中",
		"<meta http-equiv=\"refresh\" content=\"3\">",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("placeholder body does not contain %q:\n%s", want, body)
		}
	}

	// The title reaches the page through render.Placeholder, which escapes it:
	// the artifact route must not hand-build HTML around user text.
	evil := e.createNote(alice, "x<script>alert(1)</script>", "body")
	rec = serveAs(e, alice, http.MethodGet, artifactPath(evil.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("placeholder with markup title: %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "<script>") {
		t.Fatalf("title was not escaped:\n%s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "&lt;script&gt;") {
		t.Fatalf("escaped title missing:\n%s", rec.Body.String())
	}
}

// TestArtifactFailedRenderIsStated: a note with no artifact whose last render
// failed must not keep promising "正文生成中" with a refresh every three seconds.
// The reader gets the failure once, and the owner gets the reason on the page.
func TestArtifactFailedRenderIsStated(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "坏掉的图表", "body")
	if _, err := e.DB.Exec(context.Background(),
		"UPDATE notes SET render_status = 'failed', render_error = $1 WHERE id = $2",
		"chromium <missing>", n.ID); err != nil {
		t.Fatalf("mark failed: %v", err)
	}

	rec := serveAs(e, alice, http.MethodGet, artifactPath(n.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("failed page: %d %s, want 200", rec.Code, rec.Body.String())
	}
	assertArtifactHeaders(t, rec)
	body := rec.Body.String()
	for _, want := range []string{"坏掉的图表", "渲染失败", "chromium &lt;missing&gt;"} {
		if !strings.Contains(body, want) {
			t.Errorf("failed page missing %q: %s", want, body)
		}
	}
	if strings.Contains(body, "http-equiv=\"refresh\"") {
		t.Error("failed page still auto-refreshes, promising a page that is not coming")
	}
	if strings.Contains(body, "<script>") {
		t.Errorf("failed page contains a script:\n%s", body)
	}
}

// TestArtifactServesRenderedIndex: once index.html exists it replaces the
// placeholder byte for byte, and the headers still frame it.
func TestArtifactServesRenderedIndex(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "rendered", "body")
	page := "<!doctype html>\n<html><body><h1>finished</h1></body></html>\n"
	writePageFile(e, alice, n.ID, page)

	rec := serveAs(e, alice, http.MethodGet, artifactPath(n.ID))
	if rec.Code != http.StatusOK {
		t.Fatalf("rendered page: %d %s, want 200", rec.Code, rec.Body.String())
	}
	assertArtifactHeaders(t, rec)
	if got := rec.Body.String(); got != page {
		t.Fatalf("body = %q, want the index.html bytes %q", got, page)
	}
	if strings.Contains(rec.Body.String(), "正文生成中") {
		t.Fatal("served the placeholder even though index.html exists")
	}
}

// TestArtifactAssets: assets come from the note's own directory, always with
// nosniff, and only a small allowlist is inline.
func TestArtifactAssets(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")
	writeAssetFile(e, alice, n.ID, "pic.png", pngMagic)
	writeAssetFile(e, alice, n.ID, "pic.jpg", []byte("jpeg bytes"))
	writeAssetFile(e, alice, n.ID, "pic.jpeg", []byte("jpeg bytes"))
	writeAssetFile(e, alice, n.ID, "pic.webp", []byte("webp bytes"))
	writeAssetFile(e, alice, n.ID, "pic.avif", []byte("avif bytes"))
	writeAssetFile(e, alice, n.ID, "doc.pdf", []byte("%PDF-1.4\n"))
	writeAssetFile(e, alice, n.ID, "notes.txt", []byte("plain text"))
	writeAssetFile(e, alice, n.ID, "nested/deep.gif", []byte("GIF89a...."))

	for _, tc := range []struct{ name, disposition string }{
		{"pic.png", "inline"},
		{"pic.jpg", "inline"},
		{"pic.jpeg", "inline"},
		{"pic.webp", "inline"},
		{"doc.pdf", "inline"},
		{"nested/deep.gif", "inline"},
		{"pic.avif", "attachment"},
		{"notes.txt", "attachment"},
	} {
		rec := serveAs(e, alice, http.MethodGet, artifactPath(n.ID)+"assets/"+tc.name)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s, want 200", tc.name, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("%s: X-Content-Type-Options = %q, want nosniff", tc.name, got)
		}
		if got := rec.Header().Get("Content-Disposition"); got != tc.disposition {
			t.Fatalf("%s: Content-Disposition = %q, want %q", tc.name, got, tc.disposition)
		}
	}

	pic := serveAs(e, alice, http.MethodGet, artifactPath(n.ID)+"assets/pic.png")
	if got := pic.Header().Get("Content-Type"); !strings.HasPrefix(got, "image/png") {
		t.Fatalf("png Content-Type = %q, want image/png", got)
	}
	if !bytes.Equal(pic.Body.Bytes(), pngMagic) {
		t.Fatalf("png bytes = %q, want %q", pic.Body.Bytes(), pngMagic)
	}

	// A note with no assets directory has no assets; that is a 404, not a 500.
	bare := e.createNote(alice, "no assets", "body")
	if rec := serveAs(e, alice, http.MethodGet, artifactPath(bare.ID)+"assets/pic.png"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing assets dir: %d %s, want 404", rec.Code, rec.Body.String())
	}
}

// TestArtifactUploadedHTMLIsAttachment: an uploaded .html must never render in
// the note's origin. SVG is on the attachment side for the same reason: it is a
// document that can carry script and it is not on the inline allowlist.
func TestArtifactUploadedHTMLIsAttachment(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "upload", "body")
	payload := []byte("<!doctype html><script>alert(1)</script>")
	writeAssetFile(e, alice, n.ID, "evil.html", payload)
	writeAssetFile(e, alice, n.ID, "evil.svg", []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"><script>alert(2)</script></svg>"))
	writeAssetFile(e, alice, n.ID, "evil.htm", payload)
	// FileServer treats assets/index.html as the directory index, which is
	// exactly the file a browser would render if the disposition were inline.
	writeAssetFile(e, alice, n.ID, "index.html", payload)

	for _, name := range []string{"evil.html", "evil.htm", "evil.svg"} {
		rec := serveAs(e, alice, http.MethodGet, artifactPath(n.ID)+"assets/"+name)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s, want 200", name, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Disposition"); got != "attachment" {
			t.Fatalf("%s: Content-Disposition = %q, want attachment", name, got)
		}
	}

	// A directory is not an asset: no listing, whatever the disposition says.
	dir := serveAs(e, alice, http.MethodGet, artifactPath(n.ID)+"assets/")
	if dir.Code != http.StatusNotFound {
		t.Fatalf("assets directory: %d %s, want 404", dir.Code, dir.Body.String())
	}
}

// TestArtifactAssetTraversalIsRefused: neither a plain nor an encoded dot-dot
// may reach note.md, which sits one level above assets/.
func TestArtifactAssetTraversalIsRefused(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "traversal", "SECRET-NOTE-BODY")
	writeAssetFile(e, alice, n.ID, "pic.png", pngMagic)

	for _, target := range []string{
		artifactPath(n.ID) + "assets/../note.md",
		artifactPath(n.ID) + "assets/%2e%2e/note.md",
		artifactPath(n.ID) + "assets/..%2fnote.md",
		artifactPath(n.ID) + "note.md",
	} {
		assertNoEscape(t, e, alice, target, "SECRET-NOTE-BODY")
	}
}

// TestArtifactAssetSymlinkEscapeIsNotFound: a symlink planted in assets/ must
// not become a window onto the rest of the filesystem, while a link that stays
// inside assets/ still works.
func TestArtifactAssetSymlinkEscapeIsNotFound(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "symlinks", "body")
	assetsDir := filepath.Join(noteDirOf(e, alice, n.ID), assetsName)
	if err := os.MkdirAll(assetsDir, 0o700); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}

	const marker = "OUTSIDE-ASSETS-MARKER"
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outside, []byte(marker), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	if err := os.Symlink(outside, filepath.Join(assetsDir, "abs.txt")); err != nil {
		t.Fatalf("symlink abs: %v", err)
	}
	rel, err := filepath.Rel(assetsDir, outside)
	if err != nil {
		t.Fatalf("relative path: %v", err)
	}
	if err := os.Symlink(rel, filepath.Join(assetsDir, "rel.txt")); err != nil {
		t.Fatalf("symlink rel: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(assetsDir, "up")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	for _, name := range []string{"abs.txt", "rel.txt", "up/outside.txt"} {
		rec := serveAs(e, alice, http.MethodGet, artifactPath(n.ID)+"assets/"+name)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: %d %s, want 404", name, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), marker) {
			t.Fatalf("%s leaked the outside file", name)
		}
	}

	// Even a link that stays inside the directory is refused. The disposition
	// is chosen from the URL's extension while the content type comes from the
	// file's name, so a link is a way to make one name mean another file.
	real := writeAssetFile(e, alice, n.ID, "real.png", pngMagic)
	if err := os.Symlink(real, filepath.Join(assetsDir, "alias.png")); err != nil {
		t.Fatalf("symlink alias: %v", err)
	}
	rec := serveAs(e, alice, http.MethodGet, artifactPath(n.ID)+"assets/alias.png")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("inside symlink: %d %s, want 404", rec.Code, rec.Body.String())
	}
	if bytes.Contains(rec.Body.Bytes(), pngMagic) {
		t.Fatalf("inside symlink served the target: %q", rec.Body.Bytes())
	}
}

// TestArtifactSymlinkedAssetCannotChangeType is the regression the review
// asked for: x.png -> evil.html must not be served as inline PNG-ish content
// while the body is HTML. The URL extension picks the disposition, so a link is
// a way to make the URL name and the file name disagree; links are refused.
func TestArtifactSymlinkedAssetCannotChangeType(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "confused", "body")
	assetsDir := filepath.Join(noteDirOf(e, alice, n.ID), assetsName)
	payload := []byte("<!doctype html><script>alert(1)</script>")
	writeAssetFile(e, alice, n.ID, "evil.html", payload)
	if err := os.Symlink(filepath.Join(assetsDir, "evil.html"), filepath.Join(assetsDir, "x.png")); err != nil {
		t.Fatalf("symlink x.png: %v", err)
	}

	rec := serveAs(e, alice, http.MethodGet, artifactPath(n.ID)+"assets/x.png")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("x.png -> evil.html: %d %s, want 404", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "<script>") {
		t.Fatalf("symlinked asset served its HTML target: %s", rec.Body.String())
	}
	if got := rec.Header().Get("Content-Disposition"); strings.EqualFold(got, "inline") {
		t.Fatalf("symlinked asset answered inline")
	}
}

// TestArtifactSymlinkedAssetsDirectoryIs404: the assets directory itself must be
// a real directory. Adopting a symlink as the serving root would serve whatever
// it points at.
func TestArtifactSymlinkedAssetsDirectoryIs404(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "rootlink", "body")
	assetsDir := filepath.Join(noteDirOf(e, alice, n.ID), assetsName)
	if err := os.RemoveAll(assetsDir); err != nil {
		t.Fatalf("clear assets: %v", err)
	}
	outside := t.TempDir()
	const marker = "OUTSIDE-ASSETS-MARKER"
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte(marker), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	if err := os.Symlink(outside, assetsDir); err != nil {
		t.Fatalf("symlink assets: %v", err)
	}

	for _, target := range []string{
		artifactPath(n.ID) + "assets/secret.txt",
		artifactPath(n.ID) + "assets/",
	} {
		rec := serveAs(e, alice, http.MethodGet, target)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: %d %s, want 404", target, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), marker) {
			t.Fatalf("GET %s served content outside the note", target)
		}
	}
}

// TestArtifactDirectoryIs404: nothing under assets/ that resolves to a
// directory is served, so FileServer never renders a listing and never redirects
// a directory URL.
func TestArtifactDirectoryIs404(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "dirs", "body")
	writeAssetFile(e, alice, n.ID, "sub/index.html", []byte("<!doctype html><script>alert(1)</script>"))

	for _, target := range []string{
		artifactPath(n.ID) + "assets/",
		artifactPath(n.ID) + "assets/sub",
		artifactPath(n.ID) + "assets/sub/",
	} {
		rec := serveAs(e, alice, http.MethodGet, target)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: %d %s, want 404", target, rec.Code, rec.Body.String())
		}
		code, _ := decodeErrorBody(t, rec)
		if code != "not_found" {
			t.Fatalf("GET %s: error code %q, want not_found (JSON envelope)", target, code)
		}
		if strings.Contains(rec.Body.String(), "<script>") {
			t.Fatalf("GET %s listed the directory: %s", target, rec.Body.String())
		}
	}

	// A file inside a directory is still an asset, with the download disposition.
	rec := serveAs(e, alice, http.MethodGet, artifactPath(n.ID)+"assets/sub/index.html")
	if rec.Code != http.StatusOK {
		t.Fatalf("nested file: %d %s, want 200", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Disposition"); got != "attachment" {
		t.Fatalf("nested file: Content-Disposition = %q, want attachment", got)
	}
}

// TestArtifactInvalidAssetNamesAre404: names the filesystem cannot represent
// (a NUL byte) are 404s in the JSON envelope, not 500s from EvalSymlinks.
func TestArtifactInvalidAssetNamesAre404(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "names", "body")
	writeAssetFile(e, alice, n.ID, "pic.png", pngMagic)

	for _, target := range []string{
		artifactPath(n.ID) + "assets/pic.png%00.txt",
		artifactPath(n.ID) + "assets/%00",
	} {
		rec := serveAs(e, alice, http.MethodGet, target)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: %d %s, want 404", target, rec.Code, rec.Body.String())
		}
		code, _ := decodeErrorBody(t, rec)
		if code != "not_found" {
			t.Fatalf("GET %s: error code %q, want not_found", target, code)
		}
	}
}

// TestArtifactUnknownAndNonCanonicalIDsAre404: ids are validated before any
// filesystem access and the canonical spelling is the only one that resolves.
func TestArtifactUnknownAndNonCanonicalIDsAre404(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "ids", "body")
	unknown := note.NewID() // canonical, but never created
	targets := []string{
		artifactPath(unknown),
		artifactPath(unknown) + "assets/pic.png",
	}
	// A generated ULID can contain digits only; then there is no lower-case
	// spelling to test and the unknown-id cases above already ran.
	if lower := strings.ToLower(n.ID); lower != n.ID {
		targets = append(targets, artifactPath(lower), "/n/"+lower)
	}

	for _, target := range targets {
		if rec := serveAs(e, alice, http.MethodGet, target); rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: %d %s, want 404", target, rec.Code, rec.Body.String())
		}
	}
}

// TestArtifactUnknownSubpathIs404: the /n/{id}/ pattern matches the whole
// subtree, but only its root is the page; a deeper path must not borrow the
// prefix to reach the note's files.
func TestArtifactUnknownSubpathIs404(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "subpaths", "body")
	writePageFile(e, alice, n.ID, "<!doctype html><p>page</p>")

	for _, target := range []string{
		artifactPath(n.ID) + "note.md",
		artifactPath(n.ID) + "index.html",
		artifactPath(n.ID) + "extra/",
	} {
		rec := serveAs(e, alice, http.MethodGet, target)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: %d %s, want 404", target, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "page") {
			t.Fatalf("GET %s leaked the page: %s", target, rec.Body.String())
		}
	}
}

// TestArtifactHeadHasNoBody: HEAD is a GET without the body, everywhere.
func TestArtifactHeadHasNoBody(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "head", "body")
	writePageFile(e, alice, n.ID, "<!doctype html><p>page</p>")
	writeAssetFile(e, alice, n.ID, "pic.png", pngMagic)

	for _, target := range []string{
		artifactPath(n.ID),
		artifactPath(n.ID) + "assets/pic.png",
	} {
		rec := serveAs(e, alice, http.MethodHead, target)
		if rec.Code != http.StatusOK {
			t.Fatalf("HEAD %s: %d, want 200", target, rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("HEAD %s: body = %q, want empty", target, rec.Body.String())
		}
	}
	rec := serveAs(e, alice, http.MethodHead, "/n/"+n.ID)
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("HEAD no-slash: %d, want 301", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("HEAD no-slash body = %q, want empty", rec.Body.String())
	}
}

// TestArtifactWrongMethodIs405: writes and unknown methods get the standard
// envelope and an Allow header listing exactly what the route answers.
func TestArtifactWrongMethodIs405(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "methods", "body")
	writeAssetFile(e, alice, n.ID, "pic.png", pngMagic)

	for _, tc := range []struct{ method, target string }{
		{http.MethodPost, artifactPath(n.ID)},
		{http.MethodPut, "/n/" + n.ID},
		{http.MethodDelete, artifactPath(n.ID) + "assets/pic.png"},
	} {
		rec := serveAs(e, alice, tc.method, tc.target)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: %d %s, want 405", tc.method, tc.target, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
			t.Fatalf("%s %s: Allow = %q, want %q", tc.method, tc.target, got, "GET, HEAD")
		}
		if code, _ := decodeErrorBody(t, rec); code != "method_not_allowed" {
			t.Fatalf("%s %s: code = %q, want method_not_allowed", tc.method, tc.target, code)
		}
	}
}
