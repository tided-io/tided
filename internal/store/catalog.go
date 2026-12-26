package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type projectCatalog struct {
	UpdatedAt      time.Time `json:"updated_at"`
	DirModUnixNano int64     `json:"dir_mod_unix_nano"`
	Modules        []Module  `json:"modules"`
}

func catalogPath(project string) string {
	return filepath.Join(Root(), "catalogs", project+".json")
}

func invalidateCatalog(project string) {
	if ValidateIdent(project) != nil {
		return
	}
	_ = os.Remove(catalogPath(project))
}

func readProjectCatalog(project string) ([]Module, bool) {
	pdir := filepath.Join(Root(), "modules", project)
	cp := catalogPath(project)
	dInfo, err := os.Stat(pdir)
	if err != nil {
		return nil, false
	}
	var cat projectCatalog
	if err := readJSON(cp, &cat); err != nil {
		return nil, false
	}
	// If any module subdirectory was added or removed directly on disk, rebuild immediately.
	if cat.DirModUnixNano == 0 || dInfo.ModTime().UnixNano() != cat.DirModUnixNano {
		return nil, false
	}
	return cat.Modules, true
}

func writeProjectCatalog(project string, mods []Module) {
	if ValidateIdent(project) != nil {
		return
	}
	dInfo, err := os.Stat(filepath.Join(Root(), "modules", project))
	if err != nil {
		return
	}
	sorted := make([]Module, len(mods))
	copy(sorted, mods)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Name < sorted[j].Name
	})
	_ = writeJSON(catalogPath(project), projectCatalog{
		UpdatedAt:      time.Now().UTC(),
		DirModUnixNano: dInfo.ModTime().UnixNano(),
		Modules:        sorted,
	})
}

// AddBatch writes a slice of module manifests efficiently in parallel (skipping disk rewrites
// when an identical manifest.json already exists) and refreshes each project's catalog.json once.
// Preserves the Add invariant: returns an error if an existing module has a different source.
func AddBatch(mods []Module) error {
	if len(mods) == 0 {
		return nil
	}
	norm := make([]Module, len(mods))
	copy(norm, mods)
	for i := range norm {
		if err := validateModule(&norm[i]); err != nil {
			return err
		}
	}
	mods = norm

	const workers = 32
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	byProj := map[string]map[string]Module{}
	var projMu sync.Mutex

	for _, m := range mods {
		m := m
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			errMu.Lock()
			failed := firstErr != nil
			errMu.Unlock()
			if failed {
				return
			}
			mpath := filepath.Join(moduleDir(m.Project, m.Name), "manifest.json")
			var old Module
			oldBytes, rerr := os.ReadFile(mpath)
			if rerr == nil && json.Unmarshal(oldBytes, &old) == nil {
				if old.Source != m.Source {
					errMu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("module %s/%s exists with source %s", m.Project, m.Name, old.Source)
					}
					errMu.Unlock()
					return
				}
				newBytes, merr := json.MarshalIndent(m, "", " ")
				if merr == nil && string(newBytes) == string(oldBytes) {
					projMu.Lock()
					if byProj[m.Project] == nil {
						byProj[m.Project] = map[string]Module{}
					}
					byProj[m.Project][m.Name] = m
					projMu.Unlock()
					return
				}
			}
			if werr := writeJSON(mpath, m); werr != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = werr
				}
				errMu.Unlock()
				return
			}
			projMu.Lock()
			if byProj[m.Project] == nil {
				byProj[m.Project] = map[string]Module{}
			}
			byProj[m.Project][m.Name] = m
			projMu.Unlock()
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}

	// Merge batch additions with any pre-existing modules in each touched project and refresh catalog.json.
	for proj := range byProj {
		invalidateCatalog(proj)
		existing, _ := scanProjectModules(proj)
		writeProjectCatalog(proj, existing)
	}
	return nil
}

func scanProjectModules(project string) ([]Module, error) {
	pdir := filepath.Join(Root(), "modules", project)
	entries, err := os.ReadDir(pdir)
	if err != nil {
		return nil, err
	}
	var out []Module
	for _, d := range entries {
		// A module name starts with a letter or digit, so a dot-prefixed directory is one a
		// removal is deleting.
		if !d.IsDir() || strings.HasPrefix(d.Name(), ".") {
			continue
		}
		var m Module
		if err := readJSON(filepath.Join(moduleDir(project, d.Name()), "manifest.json"), &m); err == nil {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out, nil
}
