package httpapi

import "sync"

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
