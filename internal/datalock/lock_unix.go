//go:build unix

package datalock

import (
	"errors"
	"os"
	"syscall"
)

// lockFile takes an exclusive non-blocking flock. EWOULDBLOCK is the only
// outcome that means "someone else holds it"; everything else is a real error.
func lockFile(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, syscall.EWOULDBLOCK), errors.Is(err, syscall.EAGAIN):
		return ErrLocked
	default:
		return err
	}
}

func unlockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
