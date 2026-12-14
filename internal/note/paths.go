// Package note owns the on-disk note tree: paths, front-matter, atomic writes.
package note

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/oklog/ulid/v2"
)

const ulidLen = 26

// ValidULID reports whether s is a 26-character Crockford base32 ULID.
// ulid.ParseStrict is ASCII case-insensitive for Crockford characters and
// rejects the characters Crockford excludes (I, L, O, U) as well as any other
// non-base32 byte, including non-ASCII input.
func ValidULID(s string) bool {
	if len(s) != ulidLen {
		return false
	}
	_, err := ulid.ParseStrict(s)
	return err == nil
}

// NoteDir returns <dataDir>/notes/<userID>/<id>. It rejects invalid ULIDs and
// any attempt to escape the notes root through userID or id.
func NoteDir(dataDir, userID, id string) (string, error) {
	if dataDir == "" {
		return "", fmt.Errorf("note: empty data dir")
	}
	if !ValidULID(id) {
		return "", fmt.Errorf("note: invalid note id %q", id)
	}
	if !validUserID(userID) {
		return "", fmt.Errorf("note: invalid user id %q", userID)
	}

	root := filepath.Join(dataDir, "notes")
	p := filepath.Join(root, userID, id)
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return "", fmt.Errorf("note: resolve %q: %w", p, err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("note: path %q escapes %q", p, root)
	}
	return p, nil
}

// TrashDir returns <dataDir>/trash/<userID>/<id>. A deleted note keeps the same
// two-level user/id shape as the live tree, so restoring only needs the note's
// owner and id, and a purge can never touch anything outside the trash root.
func TrashDir(dataDir, userID, id string) (string, error) {
	if dataDir == "" {
		return "", fmt.Errorf("note: empty data dir")
	}
	if !ValidULID(id) {
		return "", fmt.Errorf("note: invalid note id %q", id)
	}
	if !validUserID(userID) {
		return "", fmt.Errorf("note: invalid user id %q", userID)
	}

	root := filepath.Join(dataDir, "trash")
	p := filepath.Join(root, userID, id)
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return "", fmt.Errorf("note: resolve %q: %w", p, err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("note: path %q escapes %q", p, root)
	}
	return p, nil
}

// validUserID accepts a single non-empty path segment. Users are created by
// the store in a later task, but the path layer must never trust them.
func validUserID(userID string) bool {
	if userID == "" || userID == "." || userID == ".." {
		return false
	}
	if strings.ContainsAny(userID, "/\\") || strings.ContainsRune(userID, 0) {
		return false
	}
	return true
}
