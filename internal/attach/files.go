package attach

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// readTarget reads the file an edit applies to. A symbolic link is followed: the file it points at
// is the one read and later written, and the link stays. A file that does not exist reads as
// empty.
func readTarget(path string) (target string, data []byte, exists bool, mode fs.FileMode, err error) {
	target = path
	if info, lerr := os.Lstat(path); lerr == nil && info.Mode()&fs.ModeSymlink != 0 {
		if _, serr := os.Stat(path); serr != nil {
			// Writing here would replace the link with a file.
			return "", nil, false, 0, leftAlone("%s is a link to a file that is not there", path)
		}
	}
	if resolved, rerr := filepath.EvalSymlinks(path); rerr == nil {
		target = resolved
	} else if !errors.Is(rerr, fs.ErrNotExist) {
		return "", nil, false, 0, rerr
	}
	info, serr := os.Stat(target)
	if errors.Is(serr, fs.ErrNotExist) {
		return target, nil, false, 0, nil
	}
	if serr != nil {
		return "", nil, false, 0, serr
	}
	if !info.Mode().IsRegular() {
		return "", nil, false, 0, fmt.Errorf("%s: want a regular file", path)
	}
	data, err = os.ReadFile(target)
	return target, data, true, info.Mode().Perm(), err
}

// now is the clock backups are named by. Tests may substitute it.
var now = time.Now

// writeTarget replaces target's content with data. The file as it was is kept beside it as
// <file>.tided-bak-<UTC time>, the new content is written to a temporary file in the same
// directory and renamed into place, and a file that changed since it was read is left alone.
func writeTarget(target string, was, data []byte, existed bool, mode, newMode fs.FileMode) (backup string, err error) {
	current, rerr := os.ReadFile(target)
	switch {
	case existed && rerr != nil:
		return "", rerr
	case existed && !bytes.Equal(current, was):
		return "", leftAlone("%s changed while it was being edited", target)
	case !existed && rerr == nil:
		return "", leftAlone("%s appeared while it was being written", target)
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if existed {
		if backup, err = writeBackup(target, was, mode); err != nil {
			return "", err
		}
	} else {
		mode = newMode
	}
	tmp, err := os.CreateTemp(dir, ".tided-write-*")
	if err != nil {
		return backup, err
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(name, mode)
	}
	if werr == nil {
		werr = os.Rename(name, target)
	}
	if werr != nil {
		_ = os.Remove(name)
		return backup, werr
	}
	return backup, nil
}

// writeBackup keeps data beside target under a name of its own. A backup that is already there
// is another run's copy of an earlier state, so it is never written over.
func writeBackup(target string, data []byte, mode fs.FileMode) (string, error) {
	base := target + ".tided-bak-" + now().UTC().Format("20060102T150405Z")
	for n := 1; n <= 1000; n++ {
		name := base
		if n > 1 {
			name = fmt.Sprintf("%s-%d", base, n)
		}
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		_, werr := f.Write(data)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			_ = os.Remove(name)
			return "", werr
		}
		return name, nil
	}
	return "", fmt.Errorf("%s: no free backup name", base)
}
