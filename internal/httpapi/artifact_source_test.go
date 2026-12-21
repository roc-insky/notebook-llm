package httpapi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"notebook/internal/note"
	"notebook/internal/render"
)

func artifactSourceTestDoc() note.Doc {
	return note.Doc{
		Front: note.Front{
			ID:       "01J2K3M4N5P6Q7R8S9T0V1W2X3",
			Title:    "Current title",
			Owner:    "u1",
			Revision: 1,
		},
		Body: "Current body.",
	}
}

// TestArtifactHandleAfterRename verifies that the handle checked by
// OpenCurrentArtifact is the one streamed: replacing the path with a different
// valid artifact after verification must not send the new file.
func TestArtifactHandleAfterRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, artifactFileName)
	doc := artifactSourceTestDoc()
	oldPage := []byte("<!doctype html>\n<html><body><p>old</p></body></html>\n")
	newPage := []byte("<!doctype html>\n<html><body><p>new</p></body></html>\n")
	if err := note.WriteFileAtomic(path, render.MarkArtifact(oldPage, doc), 0o600); err != nil {
		t.Fatalf("write old artifact: %v", err)
	}
	f, err := render.OpenCurrentArtifact(path, doc)
	if err != nil {
		t.Fatalf("OpenCurrentArtifact: %v", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatalf("f.Stat: %v", err)
	}

	// Swap the path atomically, just as a worker publishing the next render
	// would. The old open handle still refers to the validated inode.
	next := filepath.Join(dir, "next.html")
	if err := note.WriteFileAtomic(next, render.MarkArtifact(newPage, doc), 0o600); err != nil {
		t.Fatalf("write new artifact: %v", err)
	}
	if err := os.Rename(next, path); err != nil {
		t.Fatalf("replace artifact path: %v", err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/collections/token/notes/"+doc.Front.ID+"/", nil)
	var s Server
	s.serveArtifactFile(rec, req, f, info, "no-store")
	if rec.Code != http.StatusOK {
		t.Fatalf("serveArtifactFile: %d %s, want 200", rec.Code, rec.Body.String())
	}
	if got, want := rec.Body.Bytes(), render.MarkArtifact(oldPage, doc); !bytes.Equal(got, want) {
		t.Fatalf("served body = %q, want the verified old handle %q", got, want)
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("<p>new</p>")) {
		t.Fatal("served bytes from the replacement path instead of the validated handle")
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want text/html; charset=utf-8", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != artifactCSP {
		t.Fatalf("Content-Security-Policy = %q, want %q", got, artifactCSP)
	}
}

// TestServeNoteAssetCacheControl verifies collection callers can select
// no-store while the existing private routes keep passing no-cache.
func TestServeNoteAssetCacheControl(t *testing.T) {
	dir := t.TempDir()
	notePath := filepath.Join(dir, "note.md")
	assets := filepath.Join(dir, "assets")
	if err := os.MkdirAll(assets, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assets, "pic.png"), []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc := artifactSourceTestDoc()
	var s Server
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/collections/token/notes/"+doc.Front.ID+"/assets/pic.png", nil)
	s.serveNoteAsset(rec, req, doc, notePath, "/collections/token/notes/"+doc.Front.ID+"/assets/", "pic.png", "no-store")
	if rec.Code != http.StatusOK {
		t.Fatalf("serveNoteAsset: %d %s, want 200", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
}
