//go:build windows

package store

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/windows"
)

var (
	inProcLocksMu sync.Mutex
	inProcLocks   = map[string]*sync.Mutex{}
)

func getInProcLock(path string) *sync.Mutex {
	clean := filepath.Clean(path)
	inProcLocksMu.Lock()
	defer inProcLocksMu.Unlock()
	mu, ok := inProcLocks[clean]
	if !ok {
		mu = &sync.Mutex{}
		inProcLocks[clean] = mu
	}
	return mu
}

// LockPath acquires a blocking in-process + cross-process exclusive Windows file lock on lockPath.
func LockPath(lockPath string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, err
	}
	mu := getInProcLock(lockPath)
	mu.Lock()
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		mu.Unlock()
		return nil, err
	}
	var ol windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &ol); err != nil {
		_ = f.Close()
		mu.Unlock()
		return nil, fmt.Errorf("lock %s: %w", lockPath, err)
	}
	return func() {
		var uol windows.Overlapped
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &uol)
		_ = f.Close()
		mu.Unlock()
	}, nil
}

// TryLockPath attempts to acquire a non-blocking exclusive cross-process Windows file lock on lockPath.
func TryLockPath(lockPath string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	var ol windows.Overlapped
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	if err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &ol); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		var uol windows.Overlapped
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &uol)
		_ = f.Close()
	}, nil
}

// LockModule prevents two news refreshes from racing their read/modify/write cycle on Windows.
func LockModule(project, name string) (func(), error) {
	if err := ValidateIdent(project); err != nil {
		return nil, fmt.Errorf("project: %w", err)
	}
	if err := ValidateIdent(name); err != nil {
		return nil, fmt.Errorf("module: %w", err)
	}
	unlock, err := TryLockPath(filepath.Join(moduleDir(project, name), "refresh.lock"))
	if err != nil {
		return nil, fmt.Errorf("module refresh already running: %w", err)
	}
	return unlock, nil
}

func syncFile(f *os.File) error { return f.Sync() }

// syncDir is a no-op on Windows, where a directory cannot be opened for Sync.
func syncDir(string) error { return nil }
