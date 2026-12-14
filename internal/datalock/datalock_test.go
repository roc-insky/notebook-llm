package datalock

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestAcquireCreatesLockFile pins the on-disk contract: the lock lives in
// <data>/notebook.lock, is created on demand, and Close is idempotent because
// every verb defers it.
func TestAcquireCreatesLockFile(t *testing.T) {
	dir := t.TempDir()
	lock, err := Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	want := filepath.Join(dir, FileName)
	if lock.Path() != want {
		t.Fatalf("Path() = %q, want %q", lock.Path(), want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("lock file: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// TestSameProcessSecondAcquireIsRefused: flock ties the lock to the open file
// description, so a second open in the same process is a second holder and must
// be refused too. That is what protects the CLI from its own tests and from a
// second invocation racing the first.
func TestSameProcessSecondAcquireIsRefused(t *testing.T) {
	dir := t.TempDir()
	held, err := Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer held.Close()

	second, err := Acquire(dir)
	if err == nil {
		second.Close()
		t.Fatal("a second Acquire in the same process succeeded")
	}
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("error = %v, want ErrLocked", err)
	}
	if !strings.Contains(err.Error(), dir) {
		t.Fatalf("error = %q, want it to name %s", err, dir)
	}
}

// TestSecondProcessIsRefused proves the point across processes: a child process
// must not be able to take a data directory its parent holds.
func TestSecondProcessIsRefused(t *testing.T) {
	dir := t.TempDir()
	held, err := Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer held.Close()

	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcessAcquire$", "-test.v")
	cmd.Env = append(os.Environ(), "DATALOCK_HELPER_DIR="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helper process failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "helper saw the lock held") {
		t.Fatalf("helper output did not report ErrLocked:\n%s", out)
	}
}

// TestHelperProcessAcquire is the child side of TestSecondProcessIsRefused; it
// is skipped during a normal run.
func TestHelperProcessAcquire(t *testing.T) {
	dir := os.Getenv("DATALOCK_HELPER_DIR")
	if dir == "" {
		t.Skip("helper for TestSecondProcessIsRefused")
	}
	lock, err := Acquire(dir)
	if err == nil {
		lock.Close()
		t.Fatal("the helper acquired a data directory the parent holds")
	}
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("helper error = %v, want ErrLocked", err)
	}
	t.Log("helper saw the lock held")
}

// TestAcquireExistingDoesNotCreate: restore must not create a data directory
// just to lock it, and must report a non-directory clearly.
func TestAcquireExistingDoesNotCreate(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")
	lock, err := AcquireExisting(missing)
	if err != nil || lock != nil {
		t.Fatalf("AcquireExisting(missing) = %v, %v; want nil, nil", lock, err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("AcquireExisting created %s", missing)
	}

	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireExisting(file); err == nil {
		t.Fatal("AcquireExisting accepted a regular file")
	}
}

// TestAcquireExistingLocks: with the directory present the lock is taken and
// a second holder is refused.
func TestAcquireExistingLocks(t *testing.T) {
	dir := t.TempDir()
	held, err := AcquireExisting(dir)
	if err != nil || held == nil {
		t.Fatalf("AcquireExisting = %v, %v", held, err)
	}
	defer held.Close()
	if _, err := AcquireExisting(dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("second AcquireExisting error = %v, want ErrLocked", err)
	}
}
