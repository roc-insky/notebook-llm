package note_test

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"notebook/internal/note"
)

// assertNoTempFiles fails if WriteAtomic left behind a temporary file.
func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-note-") {
			t.Fatalf("left temp file %q", e.Name())
		}
	}
}

func TestWriteAtomicLeavesNoTempOnSuccess(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "note.md")
	if _, err := note.WriteAtomic(p, note.Doc{Front: note.Front{ID: "01J", Revision: 1}, Body: "x"}); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(d)
	if len(entries) != 1 {
		t.Fatalf("left %d files", len(entries))
	}
	if entries[0].Name() != "note.md" {
		t.Fatalf("entry = %q", entries[0].Name())
	}
}

func TestWriteAtomicWritesExactlyAndDoesNotBump(t *testing.T) {
	d := docWith("body\n")
	p := filepath.Join(t.TempDir(), "note.md")
	got, err := note.WriteAtomic(p, d)
	if err != nil {
		t.Fatal(err)
	}
	if got.Front.Revision != d.Front.Revision {
		t.Fatalf("revision bumped to %d", got.Front.Revision)
	}
	if !got.Front.UpdatedAt.Equal(d.Front.UpdatedAt) {
		t.Fatalf("updatedAt changed to %v", got.Front.UpdatedAt)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	want := mustEncode(t, d)
	if !bytes.Equal(raw, want) {
		t.Fatalf("bytes on disk differ from Encode:\ngot:\n%s\nwant:\n%s", raw, want)
	}
	back, err := note.Read(p)
	if err != nil {
		t.Fatal(err)
	}
	if !back.Front.UpdatedAt.Equal(got.Front.UpdatedAt) || back.Body != got.Body {
		t.Fatalf("WriteAtomic return does not match file contents: %+v vs %+v", got, back)
	}
}

func TestWriteAtomicNormalizesTimesToUTC(t *testing.T) {
	shanghai := time.FixedZone("CST", 8*60*60)
	d := docWith("x")
	d.Front.UpdatedAt = time.Date(2026, 12, 14, 10, 12, 0, 500, shanghai)
	p := filepath.Join(t.TempDir(), "note.md")
	got, err := note.WriteAtomic(p, d)
	if err != nil {
		t.Fatal(err)
	}
	if got.Front.UpdatedAt.Location() != time.UTC || !got.Front.UpdatedAt.Equal(d.Front.UpdatedAt) {
		t.Fatalf("returned time = %v (%v)", got.Front.UpdatedAt, got.Front.UpdatedAt.Location())
	}
	back, err := note.Read(p)
	if err != nil {
		t.Fatal(err)
	}
	if !back.Front.UpdatedAt.Equal(got.Front.UpdatedAt) {
		t.Fatalf("file time %v, returned %v", back.Front.UpdatedAt, got.Front.UpdatedAt)
	}
}

func TestWriteAtomicFileAndDirMode(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "notes", "u1", testID)
	p := filepath.Join(nested, "note.md")
	if _, err := note.WriteAtomic(p, docWith("x")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("file mode = %o, want 600", perm)
	}
	info, err = os.Stat(nested)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("dir mode = %o, want 700", perm)
	}
}

func TestWriteAtomicErrorLeavesNoTempAndKeepsTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "note.md")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := note.WriteAtomic(target, docWith("x")); err == nil {
		t.Fatal("want error renaming onto a directory")
	}
	assertNoTempFiles(t, dir)
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() {
		t.Fatalf("target was replaced by a file")
	}
}

func TestWriteAtomicConcurrentWriters(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "note.md")
	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := note.WriteAtomic(p, docWith(fmt.Sprintf("body-%d", i)))
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	d, err := note.Read(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(d.Body, "body-") {
		t.Fatalf("body = %q", d.Body)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("left %d files", len(entries))
	}
}

func TestBackupConflictCopiesContent(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "note.md")
	original := docWith("the losing buffer\n---\nwith a separator\n")
	if _, err := note.WriteAtomic(p, original); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Unix(1765723200, 0)
	backup, err := note.BackupConflict(p, now)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "note.conflict-1765723200.md"); backup != want {
		t.Fatalf("backup path = %q, want %q", backup, want)
	}
	got, err := os.ReadFile(backup)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, before) {
		t.Fatalf("backup content differs:\ngot:\n%s\nwant:\n%s", got, before)
	}
	info, err := os.Stat(backup)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("backup mode = %o, want 600", perm)
	}
	after, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Fatalf("source changed after backup")
	}
	assertNoTempFiles(t, dir)
}

func TestBackupConflictMissingSource(t *testing.T) {
	dir := t.TempDir()
	_, err := note.BackupConflict(filepath.Join(dir, "missing.md"), time.Unix(1765723200, 0))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want fs.ErrNotExist", err)
	}
	var pe *os.PathError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want *os.PathError in chain", err)
	}
}
