// Package datalock serialises access to one notebook data directory.
//
// Every verb that opens the store — serve, the account commands, reindex,
// render, backup and purge — takes an exclusive lock on <data>/notebook.lock
// for the whole run. Without it two processes would share one data directory:
// the second serve's startup reset steals the first one's in-flight render,
// and a restore -force against a served directory silently discards writes
// made after the snapshot.
//
// The lock is advisory (flock(2)); it protects against other notebook
// processes, not against arbitrary tools editing the tree.
package datalock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// FileName is the lock file inside a data directory. It is created on first
// use and never removed: unlinking a held lock file would let a second process
// lock a fresh inode and defeat the whole mechanism.
const FileName = "notebook.lock"

// ErrLocked reports that another process holds the data directory. The
// returned error wraps it and names the directory.
var ErrLocked = errors.New("another notebook process holds the data directory")

// Lock is a held exclusive lock. The zero value is not usable; a nil *Lock is
// a no-op so callers can defer Close without checking.
type Lock struct {
	file *os.File
	path string
}

// Path returns the lock file path, or "" for a nil lock.
func (l *Lock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Acquire takes the exclusive lock for dataDir, creating the directory and the
// lock file when they do not exist. When another process holds the lock it
// fails fast with an error wrapping ErrLocked instead of waiting.
func Acquire(dataDir string) (*Lock, error) {
	return acquire(dataDir)
}

// AcquireExisting is Acquire for a data directory that may not exist yet. A
// missing directory holds no lock and returns (nil, nil), which is what a
// restore into a fresh path needs; an existing directory, empty or not, is
// still locked so a second process cannot start there mid-restore.
func AcquireExisting(dataDir string) (*Lock, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("datalock: empty data directory")
	}
	info, err := os.Stat(dataDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("datalock: stat %s: %w", dataDir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("datalock: %s is not a directory", dataDir)
	}
	return acquire(dataDir)
}

func acquire(dataDir string) (*Lock, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("datalock: empty data directory")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("datalock: create %s: %w", dataDir, err)
	}
	path := filepath.Join(dataDir, FileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("datalock: open %s: %w", path, err)
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		if errors.Is(err, ErrLocked) {
			return nil, fmt.Errorf("%w: %s", ErrLocked, dataDir)
		}
		return nil, fmt.Errorf("datalock: lock %s: %w", path, err)
	}
	return &Lock{file: f, path: path}, nil
}

// Close releases the lock. It is safe on a nil Lock and idempotent.
func (l *Lock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	unlockErr := unlockFile(l.file)
	closeErr := l.file.Close()
	l.file = nil
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}
