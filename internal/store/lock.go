package store

import (
	"os"
	"path/filepath"
	"sync"
)

// Lock ordering. The store takes two kinds of advisory lock:
//
//   - refresh.lock (LockModule): held by a news refresh for its whole fetch and write cycle;
//     non-blocking, so a second refresh fails fast instead of waiting.
//   - state.lock and budget counter locks (LockPath): blocking, held only for one short
//     read/modify/write of a single JSON file, never across network I/O and never while
//     taking another lock.
//
// A LockPath lock is therefore always the innermost lock, and refresh.lock is never taken while
// one is held, so the two cannot deadlock. The locks are advisory: they exclude TIDED processes
// that use them, not other programs. They rely on flock(2) semantics of a local filesystem.

var pathLocks sync.Map // lock file path -> *sync.Mutex

// LockPath blocks until it holds an exclusive advisory lock on the file at path, creating the file
// and its directory if needed, and returns the function that releases it. Goroutines in one
// process are serialised by an in-process mutex; separate processes are serialised by flock(2) on
// unix. On Windows only the in-process mutex applies (see lockFile). The OS drops the flock if
// the process exits, so a crash never leaves a stale lock behind.
func LockPath(path string) (func(), error) {
	v, _ := pathLocks.LoadOrStore(path, new(sync.Mutex))
	mu := v.(*sync.Mutex)
	mu.Lock()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		mu.Unlock()
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		mu.Unlock()
		return nil, err
	}
	if err := lockFile(f); err != nil {
		f.Close()
		mu.Unlock()
		return nil, err
	}
	return func() {
		unlockFile(f)
		_ = f.Close()
		mu.Unlock()
	}, nil
}

// beforeRename is a test hook called with the temp file's path after it is written and synced
// and before it replaces the target.
var beforeRename func(tmp string) error

// WriteFileAtomic replaces path with b so that a reader, or a process that crashes mid-write,
// sees either the old content or the new content, never a torn mix: the bytes go to a temp file
// in the same directory, which is fsynced and then renamed over path. The directory is fsynced
// afterwards on a best-effort basis.
func WriteFileAtomic(path string, b []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op once renamed
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if beforeRename != nil {
		if err := beforeRename(tmp); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	_ = syncDir(dir)
	return nil
}
