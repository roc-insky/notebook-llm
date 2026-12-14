package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestJunkIDsNeverMintLockEntries pins the fix for the lock map leak: the map
// is keyed by canonical ULIDs only, so a client cannot grow it with junk path
// segments, and the key space stays bounded by ids that can actually resolve.
func TestJunkIDsNeverMintLockEntries(t *testing.T) {
	s := &Server{}
	junk := strings.Repeat("z", 64<<10)

	req := httptest.NewRequest(http.MethodPut, "/api/notes/x", nil)
	req.SetPathValue("id", junk)
	rec := httptest.NewRecorder()
	if _, ok := s.lockNoteRequest(rec, req); ok {
		t.Fatal("64 KiB junk id was accepted as a lock key")
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("junk id status = %d, want 404", rec.Code)
	}

	canonical := "01J2K3M4N5P6Q7R8S9T0V1W2X3"
	req.SetPathValue("id", canonical)
	unlock, ok := s.lockNoteRequest(httptest.NewRecorder(), req)
	if !ok {
		t.Fatal("canonical ULID rejected")
	}
	unlock()

	if got := lockEntryCount(s); got != 1 {
		t.Fatalf("lock entries = %d, want exactly 1 (the canonical id)", got)
	}

	// Lowercase is a non-canonical alias: it must not mint a second entry.
	req.SetPathValue("id", strings.ToLower(canonical))
	if _, ok := s.lockNoteRequest(httptest.NewRecorder(), req); ok {
		t.Fatal("lowercase id accepted as a lock key")
	}
	if got := lockEntryCount(s); got != 1 {
		t.Fatalf("lock entries after a lowercase id = %d, want 1", got)
	}
}

func lockEntryCount(s *Server) int {
	n := 0
	s.noteLocks.Range(func(any, any) bool {
		n++
		return true
	})
	return n
}
