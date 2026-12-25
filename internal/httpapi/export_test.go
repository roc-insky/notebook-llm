package httpapi

import (
	"context"
	"sync"

	"notebook/internal/store"
)

// TestAccountMutex exposes the per-account tag write mutex so external tests
// can order competing operations deterministically.
func AccountMutexForTest(s *Server, userID string) *sync.Mutex {
	m, _ := s.tagLocks.LoadOrStore(userID, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// TestNoteLock acquires one note's write lock and returns its unlock function.
func NoteLockForTest(s *Server, noteID string) func() {
	return s.lockNote(noteID)
}

// SetNoteTagIDsAfterWriteForTest replaces the post-write tag lookup and
// returns a function that restores it.
func SetNoteTagIDsAfterWriteForTest(fn func(ctx context.Context, db *store.DB, userID, noteID string) ([]string, error)) func() {
	old := noteTagIDsAfterWrite
	noteTagIDsAfterWrite = fn
	return func() { noteTagIDsAfterWrite = old }
}
