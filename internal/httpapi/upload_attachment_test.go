package httpapi_test

import (
	"context"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"notebook/internal/store"
	"notebook/internal/upload"
)

// configureUploads saves a policy through the no-JS admin form.
func configureUploads(t *testing.T, e *testEnv, admin store.User, exts, maxMB string) {
	t.Helper()
	rec := postPageForm(e, &admin, "/admin/uploads", url.Values{"extensions": {exts}, "maxMB": {maxMB}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("configure uploads = %d %s", rec.Code, rec.Body.String())
	}
}

func TestUploadAttachmentByExtension(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")
	data := []byte("%PDF-1.4\nhello")

	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "季度[1]报告.pdf", data: data})
	if rec.Code != http.StatusOK {
		t.Fatalf("pdf upload = %d %s", rec.Code, rec.Body.String())
	}
	got := decodeJSON[uploadJSON](t, rec)
	name := assetHashPrefix(data) + "-1.pdf"
	if got.Name != name {
		t.Fatalf("name = %q, want %q", got.Name, name)
	}
	wantLink := `[季度\[1\]报告.pdf](assets/` + name + `)`
	if got.Filename != "季度[1]报告.pdf" || got.LinkMarkdown != wantLink || got.Markdown != wantLink {
		t.Fatalf("payload = %+v, want filename and link %q", got, wantLink)
	}
	if got.Type != "application/pdf" || got.SizeBytes != int64(len(data)) {
		t.Fatalf("type/size = %q/%d", got.Type, got.SizeBytes)
	}
	if got.URL != "/n/"+n.ID+"/assets/"+name {
		t.Fatalf("url = %q", got.URL)
	}
}

func TestUploadFilenameStripsPath(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")
	rec := uploadAs(e, alice, n.ID, uploadPart{filename: `C:\fakepath\报告.pdf`, data: []byte("%PDF-1.4\nx")})
	if rec.Code != http.StatusOK {
		t.Fatalf("upload = %d %s", rec.Code, rec.Body.String())
	}
	got := decodeJSON[uploadJSON](t, rec)
	if got.Filename != "报告.pdf" || got.LinkMarkdown != "[报告.pdf](assets/"+got.Name+")" {
		t.Fatalf("payload = %+v", got)
	}
}

func TestUploadAttachmentRejectsUnlistedExtension(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")
	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "installer.exe", data: []byte("MZ not allowed")})
	if rec.Code != http.StatusUnsupportedMediaType || !strings.Contains(rec.Body.String(), "unsupported_file_type") {
		t.Fatalf("exe upload = %d %s", rec.Code, rec.Body.String())
	}
	if names := readDirNames(t, filepath.Join(noteDirOf(e, alice, n.ID), assetsName)); len(names) != 0 {
		t.Fatalf("rejected upload left files: %v", names)
	}

	// A file with no suffix at all is never allowed, even if its bytes look
	// like an allowed type: the extension decides for non-images.
	rec = uploadAs(e, alice, n.ID, uploadPart{filename: "README", data: []byte("%PDF-1.4\nno suffix")})
	if rec.Code != http.StatusUnsupportedMediaType || !strings.Contains(rec.Body.String(), "unsupported_file_type") {
		t.Fatalf("no-extension upload = %d %s", rec.Code, rec.Body.String())
	}
}

func TestUploadAttachmentRespectsConfiguredLimit(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	alice := e.newUser("alice", "pw", "")
	configureUploads(t, e, admin, "pdf zip", "1")
	n := e.createNote(alice, "assets", "body")

	big := make([]byte, 1<<20+1)
	copy(big, []byte("PK\x03\x04"))
	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "big.zip", data: big})
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "asset_too_large") || !strings.Contains(rec.Body.String(), "1 MB") {
		t.Fatalf("oversized attachment = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "MiB") {
		t.Fatalf("user-facing size text must use MB: %s", rec.Body.String())
	}
	limit := make([]byte, 1<<20)
	copy(limit, []byte("PK\x03\x04"))
	if rec := uploadAs(e, alice, n.ID, uploadPart{filename: "limit.zip", data: limit}); rec.Code != http.StatusOK {
		t.Fatalf("exact limit = %d %s", rec.Code, rec.Body.String())
	}
}

func TestUploadOversizeRequestBodyReturns413(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	alice := e.newUser("alice", "pw", "")
	configureUploads(t, e, admin, "zip", "1")
	n := e.createNote(alice, "assets", "body")

	// A body larger than maxBytes + 1 MiB hits MaxBytesReader inside
	// ParseMultipartForm, so the handler must still answer 413 asset_too_large.
	huge := make([]byte, 2<<20+4<<10)
	copy(huge, []byte("PK\x03\x04"))
	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "huge.zip", data: huge})
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "asset_too_large") {
		t.Fatalf("oversized request = %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "1 MB") {
		t.Fatalf("oversized request message must carry the configured limit: %s", rec.Body.String())
	}
}

func TestUploadImageIgnoresExtensionPolicy(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	alice := e.newUser("alice", "pw", "")
	configureUploads(t, e, admin, "", "100")
	n := e.createNote(alice, "assets", "body")

	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "photo.pdf", data: pngMagic})
	if rec.Code != http.StatusOK {
		t.Fatalf("image with empty list = %d %s", rec.Code, rec.Body.String())
	}
	got := decodeJSON[uploadJSON](t, rec)
	if !strings.HasPrefix(got.Name, assetHashPrefix(pngMagic)+"-photo.") || !strings.HasSuffix(got.Name, ".png") {
		t.Fatalf("stored image name = %q", got.Name)
	}
	if got.Markdown != "![](assets/"+got.Name+")" || got.LinkMarkdown != "[photo.pdf](assets/"+got.Name+")" {
		t.Fatalf("image payload = %+v", got)
	}

	// An empty list disables attachments but never images.
	rec = uploadAs(e, alice, n.ID, uploadPart{filename: "doc.pdf", data: []byte("%PDF-1.4\nx")})
	if rec.Code != http.StatusUnsupportedMediaType || !strings.Contains(rec.Body.String(), "unsupported_file_type") {
		t.Fatalf("attachment with empty list = %d %s", rec.Code, rec.Body.String())
	}
}

func TestUploadAttachmentServedAsDownload(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	alice := e.newUser("alice", "pw", "")
	configureUploads(t, e, admin, "html pdf", "10")
	n := e.createNote(alice, "assets", "body")

	html := []byte("<script>alert(1)</script>")
	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "page.html", data: html})
	if rec.Code != http.StatusOK {
		t.Fatalf("html upload = %d %s", rec.Code, rec.Body.String())
	}
	got := decodeJSON[uploadJSON](t, rec)
	served := serveAs(e, alice, http.MethodGet, got.URL)
	if served.Code != http.StatusOK {
		t.Fatalf("GET html = %d", served.Code)
	}
	if cd := served.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
		t.Fatalf("html Content-Disposition = %q, want attachment", cd)
	}
	if served.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff: %v", served.Header())
	}

	pdf := []byte("%PDF-1.4\npdf")
	rec = uploadAs(e, alice, n.ID, uploadPart{filename: "doc.pdf", data: pdf})
	if rec.Code != http.StatusOK {
		t.Fatalf("pdf upload = %d %s", rec.Code, rec.Body.String())
	}
	got = decodeJSON[uploadJSON](t, rec)
	served = serveAs(e, alice, http.MethodGet, got.URL)
	if cd := served.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "inline") {
		t.Fatalf("pdf Content-Disposition = %q, want inline", cd)
	}
}

// TestUploadAvifAttachmentServedAsDownload pins R11: only the four sniffed
// image types and PDF are served inline. AVIF is not one of the sniffed image
// types, so even when the admin whitelists "avif" the upload must download.
func TestUploadAvifAttachmentServedAsDownload(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	alice := e.newUser("alice", "pw", "")
	configureUploads(t, e, admin, "avif", "10")
	n := e.createNote(alice, "assets", "body")

	data := []byte("avif placeholder bytes")
	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "image.avif", data: data})
	if rec.Code != http.StatusOK {
		t.Fatalf("avif upload = %d %s", rec.Code, rec.Body.String())
	}
	got := decodeJSON[uploadJSON](t, rec)
	if !strings.HasSuffix(got.Name, "-image.avif") {
		t.Fatalf("stored avif name = %q", got.Name)
	}
	if got.Type == "image/avif" || got.Markdown != "[image.avif](assets/"+got.Name+")" {
		t.Fatalf("avif payload = %+v, want a non-image attachment", got)
	}
	served := serveAs(e, alice, http.MethodGet, got.URL)
	if served.Code != http.StatusOK {
		t.Fatalf("GET avif = %d", served.Code)
	}
	if cd := served.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
		t.Fatalf("avif Content-Disposition = %q, want attachment", cd)
	}
	if served.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff: %v", served.Header())
	}
}

func TestUploadRejectsEmptyFile(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")

	for _, filename := range []string{"empty.pdf", "empty.png", "empty.zip"} {
		rec := uploadAs(e, alice, n.ID, uploadPart{filename: filename, data: []byte{}})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("empty %s upload = %d %s, want 400", filename, rec.Code, rec.Body.String())
		}
		if code, _ := decodeErrorBody(t, rec); code != "empty_file" {
			t.Fatalf("empty %s code = %q, want empty_file", filename, code)
		}
	}
	if names := readDirNames(t, filepath.Join(noteDirOf(e, alice, n.ID), assetsName)); len(names) != 0 {
		t.Fatalf("rejected empty upload left files: %v", names)
	}
}

func TestUploadFallsBackOnCorruptPolicy(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")
	if err := e.DB.SetSetting(context.Background(), upload.SettingKey, "corrupt"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "报告.pdf", data: []byte("%PDF-1.4\nx")})
	if rec.Code != http.StatusOK {
		t.Fatalf("upload with corrupt setting = %d %s", rec.Code, rec.Body.String())
	}
}

func TestUploadPolicyAppliesImmediately(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")
	pdf := []byte("%PDF-1.4\nx")
	zip := []byte("PK\x03\x04x")

	configureUploads(t, e, admin, "zip", "10")
	if rec := uploadAs(e, alice, n.ID, uploadPart{filename: "a.pdf", data: pdf}); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("pdf under zip-only = %d", rec.Code)
	}
	if rec := uploadAs(e, alice, n.ID, uploadPart{filename: "a.zip", data: zip}); rec.Code != http.StatusOK {
		t.Fatalf("zip under zip-only = %d %s", rec.Code, rec.Body.String())
	}
	configureUploads(t, e, admin, "pdf", "10")
	if rec := uploadAs(e, alice, n.ID, uploadPart{filename: "b.zip", data: []byte("PK\x03\x04y")}); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("zip under pdf-only = %d", rec.Code)
	}
	if rec := uploadAs(e, alice, n.ID, uploadPart{filename: "b.pdf", data: []byte("%PDF-1.4\ny")}); rec.Code != http.StatusOK {
		t.Fatalf("pdf under pdf-only = %d %s", rec.Code, rec.Body.String())
	}
}
