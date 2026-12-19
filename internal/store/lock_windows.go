//go:build windows

package store

import (
	"errors"
	"os"
)

func LockModule(project, name string) (func(), error) {
	return nil, errors.New("news refresh locking is not yet supported on Windows")
}

// lockFile is a no-op on Windows: LockPath still serialises goroutines in one process, but
// separate processes sharing a store are not excluded from each other's read/modify/write cycles.
// Writes stay atomic (temp file and rename), so files are never torn, but a concurrent update can
// be lost.
func lockFile(*os.File) error { return nil }

func unlockFile(*os.File) {}

// syncDir is a no-op on Windows, where a directory cannot be opened for Sync.
func syncDir(string) error { return nil }
