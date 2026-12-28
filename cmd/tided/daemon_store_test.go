package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// madeStore makes a store directory holding the lock file a starting command leaves.
func madeStore(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, daemonLockName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func watchedStore(t *testing.T) (root string, w *storeWatch) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not remove or rename a file or directory that is held open the way the watch holds it")
	}
	root = filepath.Join(t.TempDir(), "home")
	madeStore(t, root)
	w, err := watchStore(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.close)
	return root, w
}

func TestStoreWatchSeesARemovedStoreAndOneMadeAgain(t *testing.T) {
	root, w := watchedStore(t)
	if what := w.lost(); what != "" {
		t.Fatalf("a store that is still there was reported lost: %q", what)
	}
	if err := os.WriteFile(filepath.Join(root, "daemon.pid"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if what := w.lost(); what != "" {
		t.Fatalf("writing into the store was reported as its removal: %q", what)
	}

	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if what := w.lost(); !strings.Contains(what, "removed or replaced") {
		t.Fatalf("a removed store: lost() = %q", what)
	}

	// The watch still holds the first directory and its lock file open, so new ones at the same
	// paths cannot be given their identity.
	madeStore(t, root)
	if what := w.lost(); !strings.Contains(what, "removed or replaced") {
		t.Fatalf("a new store at the same path was taken for the store: lost() = %q", what)
	}
}

func TestStoreWatchSeesAStoreMovedAway(t *testing.T) {
	root, w := watchedStore(t)
	if err := os.Rename(root, root+".moved"); err != nil {
		t.Fatal(err)
	}
	if w.lost() == "" {
		t.Fatal("a store moved away was not reported lost")
	}
	madeStore(t, root)
	if w.lost() == "" {
		t.Fatal("a store put in the first one's place was taken for it")
	}
}

// A removal that runs while a pass is writing cannot finish: the directory stays, holding what
// the pass wrote. The lock file is what tells the daemon its store is gone all the same.
func TestStoreWatchSeesAStoreEmptiedAroundWhatAPassWrote(t *testing.T) {
	root, w := watchedStore(t)
	if err := os.Remove(filepath.Join(root, daemonLockName)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "catalogs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "catalogs", "demo.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if what := w.lost(); !strings.Contains(what, "no longer holds the "+daemonLockName) {
		t.Fatalf("a store left without its lock file: lost() = %q", what)
	}

	// A later command that uses the path again makes a new lock file. It is not the first one.
	if err := os.WriteFile(filepath.Join(root, daemonLockName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if what := w.lost(); !strings.Contains(what, "no longer holds the "+daemonLockName) {
		t.Fatalf("a new lock file was taken for the first one: lost() = %q", what)
	}
}

func TestStoreWatchKeepsGoingWhenTheStoreCannotBeRead(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads through a closed directory")
	}
	parent := filepath.Join(t.TempDir(), "parent")
	root := filepath.Join(parent, "home")
	madeStore(t, root)
	w, err := watchStore(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.close)
	if err := os.Chmod(parent, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
	if _, err := os.Stat(root); err == nil {
		t.Skip("this file system still answers under a closed parent")
	}
	if what := w.lost(); what != "" {
		t.Fatalf("a store that cannot be read was reported lost: %q", what)
	}
}

func TestStoreWatchTakesAFileInThePathForARemovedStore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not remove or rename a file or directory that is held open the way the watch holds it")
	}
	parent := filepath.Join(t.TempDir(), "parent")
	root := filepath.Join(parent, "home")
	madeStore(t, root)
	w, err := watchStore(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.close)
	if err := os.RemoveAll(parent); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(parent, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	if what := w.lost(); !strings.Contains(what, "removed or replaced") {
		t.Fatalf("a store whose parent became a file: lost() = %q", what)
	}
}

func TestStoreWatchDoesNotMakeAStore(t *testing.T) {
	dir := t.TempDir()

	missing := filepath.Join(dir, "never-made")
	if _, err := watchStore(missing); !storeMissing(err) {
		t.Fatalf("watching a store that is not there: got %v, want an error that says it is missing", err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("watching made the store directory: %v", err)
	}

	// A directory no starting command left a lock file in is not a store to watch, and the
	// watch does not make the lock file.
	bare := filepath.Join(dir, "bare")
	if err := os.Mkdir(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := watchStore(bare); !storeMissing(err) {
		t.Fatalf("watching a directory without the lock file: got %v, want an error that says it is missing", err)
	}
	if entries, err := os.ReadDir(bare); err != nil || len(entries) != 0 {
		t.Fatalf("watching wrote into the directory: %v %v", entries, err)
	}

	// A file where the store should be, or in the path to it, is a store that is not there.
	file := filepath.Join(dir, "a-file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, filepath.Join(file, "home")} {
		if _, err := watchStore(path); !storeMissing(err) {
			t.Fatalf("watching %s: got %v, want an error that says it is missing", path, err)
		}
	}
}
