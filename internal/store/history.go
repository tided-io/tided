package store

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const versionDirLayout = "2006-01-02T15-04-05.000000000Z"

// VersionSummary describes one retained snapshot of a module (R-58).
type VersionSummary struct {
	Version           int       `json:"version"`
	ID                string    `json:"id"`
	CapturedAt        time.Time `json:"captured_at"` // immutable knowable_at timestamp
	ContentRootSHA256 string    `json:"content_root_sha256,omitempty"`
	Paths             []string  `json:"paths"`
	Bytes             int       `json:"bytes"`
	// RobotsPolicy is "operator_opt_out" when the fetch that produced or last confirmed this
	// version skipped a robots.txt check (DR-011), and empty when robots.txt was enforced.
	RobotsPolicy string `json:"robots_policy,omitempty"`
	// SourceAsOf is the date the source gave this content when it was captured, with its basis, and
	// is absent when it gave none (DR-007).
	SourceAsOf      time.Time `json:"source_as_of,omitzero"`
	SourceAsOfBasis string    `json:"source_as_of_basis,omitempty"`
}

type retainedVersion struct {
	summary VersionSummary
	dir     string
	idx     index
}

func loadRetainedVersionsLocked(project, name string) ([]retainedVersion, error) {
	vroot := filepath.Join(moduleDir(project, name), "versions")
	dirs, err := os.ReadDir(vroot)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, d := range dirs {
		if d.IsDir() && !strings.HasPrefix(d.Name(), ".") {
			names = append(names, d.Name())
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	sort.Strings(names)

	st := GetState(project, name)
	total := st.Versions
	if total < len(names) {
		total = len(names)
	}
	baseVersion := total - len(names) + 1

	out := make([]retainedVersion, 0, len(names))
	for i, dirName := range names {
		fullDir := filepath.Join(vroot, dirName)
		var idx index
		if err := readJSON(filepath.Join(fullDir, "index.json"), &idx); err != nil {
			continue
		}
		ts, _ := time.Parse(versionDirLayout, dirName)
		paths := make([]string, 0, len(idx.Paths))
		totalBytes := 0
		for p, e := range idx.Paths {
			paths = append(paths, p)
			totalBytes += e.Bytes
		}
		sort.Strings(paths)
		rootSHA := idx.ContentRootSHA256
		if rootSHA == "" && len(idx.Paths) > 0 {
			rootSHA = ComputeContentRoot(idx.Paths)
		}
		out = append(out, retainedVersion{
			summary: VersionSummary{
				Version:           baseVersion + i,
				ID:                dirName,
				CapturedAt:        ts.UTC(),
				ContentRootSHA256: rootSHA,
				Paths:             paths,
				Bytes:             totalBytes,
				RobotsPolicy:      cleanRobotsPolicy(idx.RobotsPolicy),
				SourceAsOf:        idx.SourceAsOf,
				SourceAsOfBasis:   idx.SourceAsOfBasis,
			},
			dir: fullDir,
			idx: idx,
		})
	}
	return out, nil
}

// ListVersions returns retained version summaries for a module, ordered newest-first (R-58).
func ListVersions(project, name string, limit int) ([]VersionSummary, error) {
	unlock, err := lockState(project, name)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if limit <= 0 {
		limit = DefaultKeepVersions
	}
	if limit > 500 {
		limit = 500
	}
	all, err := loadRetainedVersionsLocked(project, name)
	if err != nil {
		return nil, err
	}
	n := len(all)
	if n == 0 {
		return nil, nil
	}
	out := make([]VersionSummary, 0, min(n, limit))
	for i := n - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, all[i].summary)
	}
	return out, nil
}

// ResolveVersionAt returns the newest retained version whose CapturedAt is <= asOf (R-58).
func ResolveVersionAt(project, name string, asOf time.Time) (VersionSummary, error) {
	unlock, err := lockState(project, name)
	if err != nil {
		return VersionSummary{}, err
	}
	defer unlock()

	all, err := loadRetainedVersionsLocked(project, name)
	if err != nil {
		return VersionSummary{}, err
	}
	target := asOf.UTC()
	for i := len(all) - 1; i >= 0; i-- {
		if !all[i].summary.CapturedAt.IsZero() && !all[i].summary.CapturedAt.After(target) {
			return all[i].summary, nil
		}
	}
	return VersionSummary{}, fmt.Errorf("module %s/%s has no retained version at or before %s", project, name, target.Format(time.RFC3339))
}

func readSnapshotLocked(m Module, rv retainedVersion, relPath string) ([]byte, string, error) {
	if relPath != "" {
		e, ok := rv.idx.Paths[relPath]
		if !ok {
			return nil, "", fmt.Errorf("module %s/%s version %d has no path %q", m.Project, m.Name, rv.summary.Version, relPath)
		}
		b, err := ReadBlob(rv.dir, e.SHA256)
		return b, e.MIMEType, err
	}
	if len(rv.idx.Paths) == 0 {
		return nil, "", fmt.Errorf("module %s/%s version %d has no stored files", m.Project, m.Name, rv.summary.Version)
	}
	if m.Shape == "news" || m.Capture == "package" || m.Capture == "screenshot" || len(m.Tools) > 0 || m.Reader != "" {
		if e, ok := rv.idx.Paths[Path]; ok {
			b, rerr := ReadBlob(rv.dir, e.SHA256)
			if rerr == nil {
				return b, e.MIMEType, nil
			}
		}
	}
	paths := make([]string, 0, len(rv.idx.Paths))
	for p := range rv.idx.Paths {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	if len(paths) == 1 {
		e := rv.idx.Paths[paths[0]]
		b, rerr := ReadBlob(rv.dir, e.SHA256)
		return b, e.MIMEType, rerr
	}
	var out []byte
	for _, p := range paths {
		e := rv.idx.Paths[p]
		c, rerr := ReadBlob(rv.dir, e.SHA256)
		if rerr != nil {
			return nil, "", rerr
		}
		out = append(out, []byte("## "+p+"\n")...)
		out = append(out, c...)
		if len(c) == 0 || c[len(c)-1] != '\n' {
			out = append(out, '\n')
		}
	}
	return out, "text/plain", nil
}

// ReadVersion reads stored content for a specific retained version (version == 0 reads latest)
// and optional path (empty path follows Latest semantics).
func ReadVersion(project, name string, version int, relPath string) ([]byte, string, VersionSummary, error) {
	m, err := Get(project, name)
	if err != nil {
		return nil, "", VersionSummary{}, err
	}
	unlock, err := lockState(project, name)
	if err != nil {
		return nil, "", VersionSummary{}, err
	}
	defer unlock()

	all, err := loadRetainedVersionsLocked(project, name)
	if err != nil {
		return nil, "", VersionSummary{}, err
	}
	if len(all) == 0 {
		return nil, "", VersionSummary{}, fmt.Errorf("module %s/%s has no stored version yet", project, name)
	}
	var chosen *retainedVersion
	if version <= 0 {
		chosen = &all[len(all)-1]
	} else {
		for i := range all {
			if all[i].summary.Version == version {
				chosen = &all[i]
				break
			}
		}
	}
	if chosen == nil {
		return nil, "", VersionSummary{}, fmt.Errorf("module %s/%s has no retained version %d", project, name, version)
	}
	content, mime, err := readSnapshotLocked(m, *chosen, relPath)
	return content, mime, chosen.summary, err
}
