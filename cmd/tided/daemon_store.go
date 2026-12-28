package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// daemonLockName is the file a command takes a lock on before it starts a daemon. It is made in
// the store by that command and never by the daemon.
const daemonLockName = "daemon.lock"

// storeWatch tells a daemon nobody supervises when the store it was started for is gone. A
// command that starts the daemon (`tided add`, `tided sync`, `tided upkeep register`) leaves it
// detached and exits, so a store removed underneath it (a scratch TIDED_HOME a test deleted, a
// home removed by hand) would otherwise leave it ticking over nothing until the next reboot.
//
// The store is two things: the directory, and the lock file the starting command left in it. A
// removal can run while a pass is writing, and what the pass writes then stays behind in the
// directory the removal could not finish. The lock file is the one thing in the store the daemon
// never writes, so a removal takes it and no pass puts it back.
type storeWatch struct {
	root, lockPath string
	// dir and lock stay open for the life of the watch. While they are open the file system
	// cannot hand their identity to new ones, so a store removed and made again never passes for
	// the store this daemon serves.
	dir, lock         *os.File
	dirInfo, lockInfo os.FileInfo
}

// watchStore opens the store directory and its lock file and records them as they are now. It
// makes neither: for a store that is already gone the error says so (storeMissing).
func watchStore(root string) (*storeWatch, error) {
	w := &storeWatch{root: root, lockPath: filepath.Join(root, daemonLockName)}
	var err error
	if w.dir, w.dirInfo, err = openAndStat(root); err != nil {
		return nil, err
	}
	if !w.dirInfo.IsDir() {
		w.close()
		return nil, &fs.PathError{Op: "open", Path: root, Err: syscall.ENOTDIR}
	}
	if w.lock, w.lockInfo, err = openAndStat(w.lockPath); err != nil {
		w.close()
		return nil, err
	}
	return w, nil
}

func openAndStat(path string) (*os.File, os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// storeMissing reports whether err says the path is not there: nothing has that name, or a part
// of the path that has to be a directory is not one. Any other error, a permission change for
// one, says nothing about a removal.
func storeMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// lost reports what the store lost since the watch began, or "" while it is still the store this
// daemon was started for: the directory was removed or replaced, or the lock file the starting
// command left in it is gone or is another file. A removal that could not finish leaves the
// directory without that file. The watch does not ask why either changed.
func (w *storeWatch) lost() string {
	if replaced(w.root, w.dirInfo) {
		return "was removed or replaced"
	}
	if replaced(w.lockPath, w.lockInfo) {
		return "no longer holds the " + daemonLockName + " this daemon started with"
	}
	return ""
}

// replaced reports whether path no longer names the file it named when the watch began.
func replaced(path string, was os.FileInfo) bool {
	now, err := os.Stat(path)
	if err != nil {
		return storeMissing(err)
	}
	// Windows reads a file's identity only when it is asked for, and a file whose identity
	// cannot be read is not the same file as itself. Like any error that is not a missing
	// path, that says nothing about a removal.
	if !os.SameFile(now, now) {
		return false
	}
	return !os.SameFile(was, now)
}

// close releases the directory and the lock file. It is safe on a nil watch.
func (w *storeWatch) close() {
	if w == nil {
		return
	}
	if w.dir != nil {
		_ = w.dir.Close()
	}
	if w.lock != nil {
		_ = w.lock.Close()
	}
}
