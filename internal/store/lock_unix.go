//go:build !windows

package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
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

// LockPath acquires a blocking in-process + cross-process exclusive flock on lockPath.
// The OS releases the lock automatically if the process exits or crashes.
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
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		mu.Unlock()
		return nil, fmt.Errorf("lock %s: %w", lockPath, err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		mu.Unlock()
	}, nil
}

// TryLockPath attempts to acquire a non-blocking exclusive cross-process flock on lockPath.
func TryLockPath(lockPath string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// LockModule prevents two news refreshes from racing their read/modify/write cycle.
// The OS releases the lock if the process exits, including after a crash.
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

// syncFile flushes file data to the OS/storage controller via POSIX fsync(2).
// On macOS, Go's os.File.Sync invokes F_FULLFSYNC (a serialized physical drive cache flush that
// drops multi-thousand-URL Mac mini sweeps by ~10x); set TIDED_FULLFSYNC=1 to force F_FULLFSYNC.
func syncFile(f *os.File) error {
	if os.Getenv("TIDED_FULLFSYNC") == "1" {
		return f.Sync()
	}
	for {
		err := syscall.Fsync(int(f.Fd()))
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// syncDir flushes a directory entry change (a rename) via POSIX fsync(2) (or F_FULLFSYNC if opted in).
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return syncFile(d)
}
