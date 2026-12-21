package render_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"notebook/internal/note"
	"notebook/internal/render"
)

func artifactTestDoc() note.Doc {
	return note.Doc{
		Front: note.Front{
			ID:       "01J2K3M4N5P6Q7R8S9T0V1W2X3",
			Title:    "Current title",
			Owner:    "u1",
			Revision: 3,
			TagIDs:   []string{"tag-a"},
		},
		Body: "Current **body** for the artifact.",
	}
}

func writeArtifact(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write artifact: %v", err)
	}
}

// TestArtifactSource verifies that OpenCurrentArtifact only accepts the
// atomically published page whose first line fingerprints the current note's
// title and body, and returns a handle positioned at the start of that page.
func TestArtifactSource(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "index.html")
	doc := artifactTestDoc()
	page := []byte("<!doctype html>\n<html><body><h1>current</h1></body></html>\n")
	marked := render.MarkArtifact(page, doc)
	writeArtifact(t, path, marked)

	// The current note opens, and the handle is the marked file at offset zero.
	f, err := render.OpenCurrentArtifact(path, doc)
	if err != nil {
		t.Fatalf("OpenCurrentArtifact current: %v", err)
	}
	got, err := io.ReadAll(f)
	if err != nil {
		f.Close()
		t.Fatalf("read opened artifact: %v", err)
	}
	f.Close()
	if !bytes.Equal(got, marked) {
		t.Fatalf("opened artifact = %q, want marked page %q", got, marked)
	}

	// Revision and tag changes do not change the rendered title or body, so the
	// already-published artifact remains valid.
	tagsOnly := doc
	tagsOnly.Front.Revision = 99
	tagsOnly.Front.TagIDs = []string{"tag-b", "tag-c"}
	f, err = render.OpenCurrentArtifact(path, tagsOnly)
	if err != nil {
		t.Fatalf("OpenCurrentArtifact after revision/tag change: %v", err)
	}
	f.Close()

	// Any change to the fingerprinted fields must reject the old page.
	for name, changed := range map[string]note.Doc{
		"title": {Front: func() note.Front { fr := doc.Front; fr.Title = "Changed title"; return fr }(), Body: doc.Body},
		"body":  {Front: doc.Front, Body: doc.Body + " changed"},
		"owner": {Front: func() note.Front { fr := doc.Front; fr.Owner = "u2"; return fr }(), Body: doc.Body},
		"id":    {Front: func() note.Front { fr := doc.Front; fr.ID = "01J2K3M4N5P6Q7R8S9T0V1W2X4"; return fr }(), Body: doc.Body},
	} {
		f, err := render.OpenCurrentArtifact(path, changed)
		if err == nil {
			f.Close()
			t.Fatalf("OpenCurrentArtifact accepted artifact for changed %s", name)
		}
		if f != nil {
			t.Fatalf("OpenCurrentArtifact returned a handle with the error for changed %s", name)
		}
		if !errors.Is(err, render.ErrArtifactStale) {
			t.Fatalf("OpenCurrentArtifact changed %s error = %v, want ErrArtifactStale", name, err)
		}
	}

	// An old unmarked artifact from before this marker existed is not valid.
	writeArtifact(t, path, page)
	if f, err := render.OpenCurrentArtifact(path, doc); err == nil {
		f.Close()
		t.Fatal("OpenCurrentArtifact accepted an unmarked artifact")
	} else if !errors.Is(err, render.ErrArtifactStale) {
		t.Fatalf("OpenCurrentArtifact unmarked error = %v, want ErrArtifactStale", err)
	}

	// A corrupt marker (here, one hex digit of the digest) is rejected.
	corrupt := append([]byte(nil), marked...)
	const hexStart = len("<!--notebook-artifact:1 sha256=")
	if corrupt[hexStart] == '0' {
		corrupt[hexStart] = '1'
	} else {
		corrupt[hexStart] = '0'
	}
	writeArtifact(t, path, corrupt)
	if f, err := render.OpenCurrentArtifact(path, doc); err == nil {
		f.Close()
		t.Fatal("OpenCurrentArtifact accepted an artifact with a corrupt marker")
	} else if !errors.Is(err, render.ErrArtifactStale) {
		t.Fatalf("OpenCurrentArtifact corrupt marker error = %v, want ErrArtifactStale", err)
	}

	// The path must be a regular file, not a directory or a symlink to a
	// matching artifact.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if f, err := render.OpenCurrentArtifact(path, doc); err == nil {
		f.Close()
		t.Fatal("OpenCurrentArtifact accepted a directory")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeArtifact(t, path, marked)
	link := filepath.Join(dir, "link.html")
	if err := os.Symlink(path, link); err == nil {
		if f, err := render.OpenCurrentArtifact(link, doc); err == nil {
			f.Close()
			t.Fatal("OpenCurrentArtifact accepted a symlink")
		} else if !errors.Is(err, render.ErrArtifactStale) {
			t.Fatalf("OpenCurrentArtifact symlink error = %v, want ErrArtifactStale", err)
		}
	}

	// A missing artifact is stale (callers must not serve anything) while
	// retaining fs.ErrNotExist so callers can still diagnose the absence.
	missing := filepath.Join(dir, "missing.html")
	if f, err := render.OpenCurrentArtifact(missing, doc); err == nil {
		f.Close()
		t.Fatal("OpenCurrentArtifact accepted a missing artifact")
	} else if !errors.Is(err, render.ErrArtifactStale) {
		t.Fatalf("OpenCurrentArtifact missing error = %v, want ErrArtifactStale", err)
	} else if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("OpenCurrentArtifact missing error = %v, want fs.ErrNotExist", err)
	}
}

// TestArtifactReferencedAssets extracts only canonical relative assets/ paths
// that are actually referenced by images or links in the current artifact.
func TestArtifactReferencedAssets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "index.html")
	doc := artifactTestDoc()
	page := []byte(`<!doctype html>
<html><body>
<img src="assets/pic.png">
<a href="assets/nested/doc.pdf">doc</a>
<a href="assets/notes.txt">notes</a>
<!-- The old artifact referenced assets/old.png; this one does not. -->
<img src="https://example.com/assets/ext.png">
<a href="https://example.com/assets/ext.pdf">external</a>
<a href="#fragment">fragment</a>
<a href="note.md">note</a>
<link rel="stylesheet" href="assets/style.css">
<script src="assets/app.js"></script>
<img src="./assets/alias-dot.png">
<img src="/assets/alias-root.png">
<img src="assets/../alias-up.png">
<img src="assets/sub/../alias-clean.png">
<img src="assets//alias-double.png">
<img src="assets/alias-query.png?x=1">
<a href="assets/alias-fragment.png#x">alias</a>
<img src="assets/alias-encoded%2Fslash.png">
<img src="assets/%61lias-pct.png">
<img src="assets/alias space.png">
<img src="assets/encoded%20space.png">
<a href="assets/nested/file.txt">nested</a>
</body></html>
`)
	writeArtifact(t, path, render.MarkArtifact(page, doc))
	// The assets directory contains both current and old files; extraction
	// must trust the verified artifact, not the directory contents.
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeArtifact(t, filepath.Join(dir, "assets", "old.png"), []byte("old"))

	f, err := render.OpenCurrentArtifact(path, doc)
	if err != nil {
		t.Fatalf("OpenCurrentArtifact: %v", err)
	}
	defer f.Close()
	names, err := render.ArtifactAssetNames(f)
	if err != nil {
		t.Fatalf("ArtifactAssetNames: %v", err)
	}
	want := map[string]struct{}{
		"pic.png":           {},
		"nested/doc.pdf":    {},
		"notes.txt":         {},
		"nested/file.txt":   {},
		"encoded space.png": {},
	}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("ArtifactAssetNames = %v, want %v", names, want)
	}
	// Extraction must leave the same handle at the start so the verified file
	// can be streamed after its references are checked.
	body, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read after ArtifactAssetNames: %v", err)
	}
	if !bytes.Equal(body, render.MarkArtifact(page, doc)) {
		t.Fatal("ArtifactAssetNames did not leave the handle at the start of the artifact")
	}
}

// TestArtifactMarkdownAssetPaths renders real Markdown through the production
// pipeline: goldmark escapes spaces but leaves parentheses literal, so the
// artifact contains assets/pic%20(1).png and assets/doc%20(1).pdf. Extraction
// must accept those canonical renderer spellings for images and attachments.
func TestArtifactMarkdownAssetPaths(t *testing.T) {
	dir := t.TempDir()
	doc := artifactTestDoc()
	source := []byte("![pic](<assets/pic (1).png>)\n\n[attachment](<assets/doc (1).pdf>)\n")
	fragment, _, err := render.MarkdownWithImages(context.Background(), source, render.NewImageFetcher(filepath.Join(dir, "assets")))
	if err != nil {
		t.Fatalf("MarkdownWithImages: %v", err)
	}
	for _, want := range []string{
		`src="assets/pic%20(1).png"`,
		`href="assets/doc%20(1).pdf"`,
	} {
		if !strings.Contains(fragment, want) {
			t.Fatalf("MarkdownWithImages fragment = %q, missing renderer path %q", fragment, want)
		}
	}

	path := filepath.Join(dir, "index.html")
	page := render.Page(fragment, render.CSS(), doc.Front.Title)
	writeArtifact(t, path, render.MarkArtifact(page, doc))
	f, err := render.OpenCurrentArtifact(path, doc)
	if err != nil {
		t.Fatalf("OpenCurrentArtifact: %v", err)
	}
	defer f.Close()
	names, err := render.ArtifactAssetNames(f)
	if err != nil {
		t.Fatalf("ArtifactAssetNames: %v", err)
	}
	want := map[string]struct{}{
		"pic (1).png": {},
		"doc (1).pdf": {},
	}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("ArtifactAssetNames = %v, want %v", names, want)
	}
}
