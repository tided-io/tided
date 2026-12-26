package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DefaultKeepVersions is the per-module version retention when the manifest sets no
// keep_versions (docs/DESIGN.md §6.5).
const DefaultKeepVersions = 50

// newsKeepVersions is the fixed snapshot count kept by shape=news (PruneNews).
const newsKeepVersions = 2

// trashPrefix marks a version directory that is being removed. Like ".pending-", the leading
// dot hides it from loadIndex, so a reader never resolves a half-deleted version.
const trashPrefix = ".trash-"

// KeepVersionsFor resolves a module's retention limit: its keep_versions, else the default.
func KeepVersionsFor(m Module) int {
	if m.KeepVersions > 0 {
		return m.KeepVersions
	}
	return DefaultKeepVersions
}

// pruneModule applies generic retention after a successful store write. News keeps its own
// fixed snapshot count through PruneNews and is skipped here. Without a readable manifest the
// limit is unknown, so nothing is removed.
func pruneModule(project, name string) error {
	m, err := Get(project, name)
	if err != nil || m.Shape == "news" {
		return nil
	}
	return pruneVersions(project, name, KeepVersionsFor(m))
}

// pruneVersions keeps the newest keep version directories (never fewer than one, so the
// latest version always survives) and removes the rest. Each removed version is first renamed
// to a hidden .trash- directory, an atomic step after which no reader can select it, and only
// then deleted. Trash left behind by an interrupted prune is removed on the next call. A
// version already moved by a concurrent prune is skipped.
func pruneVersions(project, name string, keep int) error {
	if keep < 1 {
		keep = 1
	}
	root := filepath.Join(moduleDir(project, name), "versions")
	dirs, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var names, trash []string
	for _, d := range dirs {
		switch {
		case !d.IsDir():
		case strings.HasPrefix(d.Name(), trashPrefix):
			trash = append(trash, d.Name())
		case !strings.HasPrefix(d.Name(), "."):
			names = append(names, d.Name())
		}
	}
	sort.Strings(names)
	var errs []error
	for len(names) > keep {
		dst := trashPrefix + names[0]
		switch err := os.Rename(filepath.Join(root, names[0]), filepath.Join(root, dst)); {
		case err == nil:
			trash = append(trash, dst)
		case !os.IsNotExist(err):
			errs = append(errs, err)
		}
		names = names[1:]
	}
	for _, t := range trash {
		if err := os.RemoveAll(filepath.Join(root, t)); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("version retention: %w", err)
	}
	return nil
}

// Remove deletes a module: its manifest, its state and every stored version. The manifest goes
// first, under the module's state lock, and from that step no reader resolves the module and no
// listing shows it. The directory is then renamed to a hidden name in the project directory and
// deleted; a hidden directory left behind by an interrupted removal is deleted by the next one in
// the project. Blobs the versions held are collected by GCBlobs like any unreferenced blob.
// Removing a module that is not there is not an error.
func Remove(project, name string) error {
	if err := ValidateIdent(project); err != nil {
		return fmt.Errorf("project: %w", err)
	}
	if err := ValidateIdent(name); err != nil {
		return fmt.Errorf("module: %w", err)
	}
	pdir := filepath.Join(Root(), "modules", project)
	dir := moduleDir(project, name)
	defer invalidateCatalog(project)
	defer sweepModuleTrash(pdir)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil
	}
	unlock, err := lockState(project, name)
	if err != nil {
		return err
	}
	rerr := os.Remove(filepath.Join(dir, "manifest.json"))
	unlock()
	if rerr != nil && !os.IsNotExist(rerr) {
		return fmt.Errorf("remove %s/%s: %w", project, name, rerr)
	}
	trash := filepath.Join(pdir, trashPrefix+name+"-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	if err := os.Rename(dir, trash); err != nil {
		// A platform that will not rename a directory in use still lets the files go one by one.
		trash = dir
	}
	if err := os.RemoveAll(trash); err != nil {
		return fmt.Errorf("remove %s/%s: %w", project, name, err)
	}
	return nil
}

// sweepModuleTrash deletes hidden directories a removal left in a project directory.
func sweepModuleTrash(pdir string) {
	entries, err := os.ReadDir(pdir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), trashPrefix) {
			_ = os.RemoveAll(filepath.Join(pdir, e.Name()))
		}
	}
}
