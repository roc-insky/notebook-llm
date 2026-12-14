//go:build !unix

package datalock

import (
	"fmt"
	"os"
	"runtime"
)

// lockFile has no portable implementation outside unix. Failing loudly beats
// pretending the data directory is protected: two processes on one store is
// exactly the corruption this package exists to prevent.
func lockFile(*os.File) error {
	return fmt.Errorf("datalock: data directory locks are not supported on %s", runtime.GOOS)
}

func unlockFile(*os.File) error { return nil }
