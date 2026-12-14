package httpapi

// Containment unit tests: the dot-dot probes in artifact_test.go are cleaned by
// ServeMux before the handler runs, so they cannot prove the filesystem layer
// refuses anything. These tests call assetFS.Open and newAssetFS directly,
// where the check actually lives.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// newAssetFixture returns an assets directory with one real file and a note.md
// sitting next to it, plus the opened assetFS.
func newAssetFixture(t *testing.T) (assetFS, string) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "assets")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(base, "note.md"), []byte("SECRET-NOTE-BODY"), 0o600); err != nil {
		t.Fatalf("write note.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "pic.png"), []byte("PNG"), 0o600); err != nil {
		t.Fatalf("write pic.png: %v", err)
	}
	a, err := newAssetFS(root)
	if err != nil {
		t.Fatalf("newAssetFS: %v", err)
	}
	return a, root
}

func TestAssetFSOpenRefusesTraversal(t *testing.T) {
	a, _ := newAssetFixture(t)
	for _, name := range []string{
		"/../note.md",
		"../note.md",
		"/a/../../note.md",
		"/sub/../../note.md",
		"..",
		"/.",
	} {
		f, err := a.Open(name)
		if !errors.Is(err, fs.ErrNotExist) {
			if f != nil {
				f.Close()
			}
			t.Fatalf("Open(%q) error = %v, want fs.ErrNotExist", name, err)
		}
	}

	f, err := a.Open("/pic.png")
	if err != nil {
		t.Fatalf("Open(/pic.png): %v", err)
	}
	f.Close()
}

func TestAssetFSOpenRefusesSymlinks(t *testing.T) {
	a, root := newAssetFixture(t)
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outside, []byte("OUTSIDE"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.Symlink(filepath.Join(root, "pic.png"), filepath.Join(root, "alias.png")); err != nil {
		t.Fatalf("symlink alias: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "abs.txt")); err != nil {
		t.Fatalf("symlink abs: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(root, "up")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	for _, name := range []string{"/alias.png", "/abs.txt", "/up/outside.txt"} {
		f, err := a.Open(name)
		if !errors.Is(err, fs.ErrNotExist) {
			if f != nil {
				f.Close()
			}
			t.Fatalf("Open(%q) error = %v, want fs.ErrNotExist", name, err)
		}
	}
}

func TestAssetFSOpenRefusesInvalidNames(t *testing.T) {
	a, _ := newAssetFixture(t)
	for _, name := range []string{
		"/pic.png\x00.txt",
		"/a//b",
		"/pic.png/",
	} {
		f, err := a.Open(name)
		if !errors.Is(err, fs.ErrNotExist) {
			if f != nil {
				f.Close()
			}
			t.Fatalf("Open(%q) error = %v, want fs.ErrNotExist", name, err)
		}
	}
}

func TestNewAssetFSRefusesSymlinkedRoot(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink link: %v", err)
	}

	if _, err := newAssetFS(link); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("newAssetFS(symlink) error = %v, want fs.ErrNotExist", err)
	}
	if _, err := newAssetFS(target); err != nil {
		t.Fatalf("newAssetFS(real dir) error = %v, want nil", err)
	}
	if _, err := newAssetFS(filepath.Join(base, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("newAssetFS(missing) error = %v, want fs.ErrNotExist", err)
	}
}
