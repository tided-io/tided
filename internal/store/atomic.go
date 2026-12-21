package store

import (
	"os"
	"path/filepath"
)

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
	if err := syncFile(f); err != nil {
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
