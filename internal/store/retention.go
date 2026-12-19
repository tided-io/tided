package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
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
