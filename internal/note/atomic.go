package note

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	noteFileMode   = 0o600
	noteDirMode    = 0o700
	tempPattern    = ".tmp-note-*"
	conflictPrefix = "note.conflict-"
	conflictSuffix = ".md"
)

// WriteAtomic writes d to path through a temporary file in the same directory:
// write, fsync, close, rename, then fsync the directory. Either the old file or
// the complete new one is visible at path, never a partial write.
//
// It writes d exactly as given and returns exactly what it wrote: Revision and
// UpdatedAt are NOT bumped, and times are normalized to UTC (the encoding the
// file holds). Callers own the revision/updatedAt policy.
func WriteAtomic(path string, d Doc) (Doc, error) {
	d.Front = normalizeFront(d.Front)

	b, err := Encode(d)
	if err != nil {
		return Doc{}, err
	}
	if err := WriteFileAtomic(path, b, noteFileMode); err != nil {
		return Doc{}, err
	}
	return d, nil
}

// WriteFileAtomic writes data to path through a temporary file in the same
// directory: write, fsync, close, rename, then fsync the directory. Either the
// old file or the complete new one is visible at path, never a partial write.
// Missing parent directories are created with the note-tree mode.
//
// mode is applied to the temporary file before it is renamed into place, so the
// final file always lands with exactly mode and is never briefly readable with
// the process umask.
//
// This is the shared primitive: WriteAtomic only encodes a Doc and delegates
// here, so every durable file under the note tree uses the same fsync+rename
// sequence. On any error the temporary file is removed and path is untouched.
func WriteFileAtomic(path string, data []byte, mode fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, noteDirMode); err != nil {
		return fmt.Errorf("note: create %s: %w", dir, err)
	}

	f, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return fmt.Errorf("note: temp file in %s: %w", dir, err)
	}
	tmp := f.Name()
	committed := false
	defer func() {
		if !committed {
			os.Remove(tmp)
		}
	}()

	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("note: write %s: %w", tmp, err)
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return fmt.Errorf("note: chmod %s: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("note: sync %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("note: close %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("note: rename %s: %w", path, err)
	}
	committed = true

	if err := syncDir(dir); err != nil {
		return fmt.Errorf("note: sync %s: %w", dir, err)
	}
	return nil
}

// BackupConflict copies the current note at path to note.conflict-<unix>.md in
// the same directory and fsyncs the copy. It returns the new path. A missing
// source returns an error wrapping os.ErrNotExist.
func BackupConflict(path string, now time.Time) (string, error) {
	src, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("note: backup %s: %w", path, err)
	}
	defer src.Close()

	dir := filepath.Dir(path)
	// O_EXCL keeps every backup: two forced overwrites in the same second must
	// produce two copies (note.conflict-<unix>.md, then ...-1.md) instead of the
	// second truncating the first, which is often the loser's only escape hatch.
	base := fmt.Sprintf("%s%d", conflictPrefix, now.Unix())
	var (
		dstPath string
		dst     *os.File
	)
	for n := 0; ; n++ {
		name := base + conflictSuffix
		if n > 0 {
			name = fmt.Sprintf("%s-%d%s", base, n, conflictSuffix)
		}
		dstPath = filepath.Join(dir, name)
		dst, err = os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, noteFileMode)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("note: backup %s: %w", path, err)
		}
	}
	cleanup := func() {
		dst.Close()
		os.Remove(dstPath)
	}

	if _, err := io.Copy(dst, src); err != nil {
		cleanup()
		return "", fmt.Errorf("note: backup %s: %w", path, err)
	}
	if err := dst.Sync(); err != nil {
		cleanup()
		return "", fmt.Errorf("note: backup %s: %w", path, err)
	}
	if err := dst.Close(); err != nil {
		os.Remove(dstPath)
		return "", fmt.Errorf("note: backup %s: %w", path, err)
	}
	if err := syncDir(dir); err != nil {
		return "", fmt.Errorf("note: backup %s: %w", path, err)
	}
	return dstPath, nil
}

// syncDir fsyncs a directory so a rename survives a crash. Some filesystems
// (and macOS in certain configurations) cannot fsync a directory and report
// EINVAL; the rename itself still succeeded, so treat that as unsupported
// rather than as a failed write.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) {
		return err
	}
	return nil
}
