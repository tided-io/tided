package store

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// versionDirs returns the visible version directories and any hidden trash directories.
func versionDirs(t *testing.T, project, name string) (visible, trash []string) {
	t.Helper()
	dirs, err := os.ReadDir(filepath.Join(moduleDir(project, name), "versions"))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		switch {
		case strings.HasPrefix(d.Name(), trashPrefix):
			trash = append(trash, d.Name())
		case !strings.HasPrefix(d.Name(), "."):
			visible = append(visible, d.Name())
		}
	}
	sort.Strings(visible)
	return visible, trash
}

func putVersion(t *testing.T, project, name, content string) string {
	t.Helper()
	changed, err := Put(project, name, []byte(content), "text/plain")
	if err != nil || !changed {
		t.Fatalf("put %q: changed=%v err=%v", content, changed, err)
	}
	_, dir := latestIndex(project, name)
	return filepath.Base(dir)
}

func TestKeepVersionsKeepsNewestN(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	m := Module{Project: "keep", Name: "raw", Source: "https://example.invalid/r", Schedule: "1h", Shape: "raw", KeepVersions: 3}
	if err := Add(m); err != nil {
		t.Fatal(err)
	}
	var written []string
	for i := range 7 {
		written = append(written, putVersion(t, m.Project, m.Name, fmt.Sprintf("v%d", i)))
		visible, trash := versionDirs(t, m.Project, m.Name)
		want := written[max(0, len(written)-3):]
		if strings.Join(visible, ",") != strings.Join(want, ",") || len(trash) != 0 {
			t.Fatalf("after %d writes: visible=%v trash=%v want=%v", i+1, visible, trash, want)
		}
	}
	got, _, err := Latest(m.Project, m.Name)
	if err != nil || string(got) != "v6" {
		t.Fatalf("latest after prune: %q %v", got, err)
	}
	s := GetState(m.Project, m.Name)
	if s.Versions != 7 || s.ChangedSince.IsZero() || !s.ChangedSince.Equal(s.FreshAsOf) {
		t.Fatalf("state after prune: %+v", s)
	}
	if _, _, ok := LatestMeta(m.Project, m.Name); !ok {
		t.Fatal("latest meta lost after prune")
	}
}

func TestKeepVersionsOneAlwaysKeepsLatest(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	m := Module{Project: "keep", Name: "one", Source: "https://example.invalid/o", Schedule: "1h", Shape: "page", KeepVersions: 1}
	if err := Add(m); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		content := fmt.Sprintf("only %d", i)
		latest := putVersion(t, m.Project, m.Name, content)
		visible, _ := versionDirs(t, m.Project, m.Name)
		if len(visible) != 1 || visible[0] != latest {
			t.Fatalf("keep=1 after %d writes: %v (latest %s)", i+1, visible, latest)
		}
		if got, _, err := Latest(m.Project, m.Name); err != nil || string(got) != content {
			t.Fatalf("latest: %q %v", got, err)
		}
	}
	// An unchanged fetch prunes too and still keeps the latest.
	if changed, err := Put(m.Project, m.Name, []byte("only 3"), "text/plain"); err != nil || changed {
		t.Fatalf("unchanged put: changed=%v err=%v", changed, err)
	}
	if visible, _ := versionDirs(t, m.Project, m.Name); len(visible) != 1 {
		t.Fatalf("unchanged put dropped the latest: %v", visible)
	}
	// pruneVersions never goes below one even when asked to.
	if err := pruneVersions(m.Project, m.Name, 0); err != nil {
		t.Fatal(err)
	}
	if visible, _ := versionDirs(t, m.Project, m.Name); len(visible) != 1 {
		t.Fatalf("keep=0 removed the latest: %v", visible)
	}
}

func TestKeepVersionsTrimsOldStoreOnNextWrite(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	m := Module{Project: "keep", Name: "old", Source: "https://example.invalid/old", Schedule: "1h", Shape: "raw"}
	if err := Add(m); err != nil {
		t.Fatal(err)
	}
	var written []string
	for i := range 6 {
		written = append(written, putVersion(t, m.Project, m.Name, fmt.Sprintf("old %d", i)))
	}
	if visible, _ := versionDirs(t, m.Project, m.Name); len(visible) != 6 {
		t.Fatalf("default retention pruned below %d: %v", DefaultKeepVersions, visible)
	}
	// Leftover trash from an interrupted prune and an unfinished write.
	vroot := filepath.Join(moduleDir(m.Project, m.Name), "versions")
	for _, d := range []string{trashPrefix + "interrupted", ".pending-unfinished"} {
		if err := os.MkdirAll(filepath.Join(vroot, d, "blobs"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m.KeepVersions = 2
	if err := Add(m); err != nil {
		t.Fatal(err)
	}
	// The next successful fetch, even with unchanged content, trims to the new limit.
	if changed, err := Put(m.Project, m.Name, []byte("old 5"), "text/plain"); err != nil || changed {
		t.Fatalf("unchanged put: changed=%v err=%v", changed, err)
	}
	visible, trash := versionDirs(t, m.Project, m.Name)
	if strings.Join(visible, ",") != strings.Join(written[4:], ",") || len(trash) != 0 {
		t.Fatalf("old store not trimmed: visible=%v trash=%v", visible, trash)
	}
	if _, err := os.Stat(filepath.Join(vroot, ".pending-unfinished")); err != nil {
		t.Fatal("prune touched a pending write:", err)
	}
	if s := GetState(m.Project, m.Name); s.Versions != 6 {
		t.Fatalf("versions count changed by prune: %d", s.Versions)
	}
}

func TestKeepVersionsValidationAndDefault(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	if got := KeepVersionsFor(Module{}); got != DefaultKeepVersions || DefaultKeepVersions != 50 {
		t.Fatalf("default keep_versions = %d", got)
	}
	if got := KeepVersionsFor(Module{KeepVersions: 7}); got != 7 {
		t.Fatalf("keep_versions = %d", got)
	}
	bad := Module{Project: "keep", Name: "neg", Source: "https://example.invalid/n", Schedule: "1h", Shape: "raw", KeepVersions: -1}
	if err := Add(bad); err == nil {
		t.Fatal("negative keep_versions accepted")
	}
	news := Module{Project: "keep", Name: "news", Source: "https://example.invalid/feed", Schedule: "1h", Shape: "news", KeepVersions: 5}
	if err := Add(news); err == nil {
		t.Fatal("keep_versions accepted on shape=news")
	}
	// Without a manifest the limit is unknown, so nothing is removed.
	for i := range 3 {
		putVersion(t, "keep", "unmanaged", fmt.Sprintf("u%d", i))
	}
	if err := pruneModule("keep", "unmanaged"); err != nil {
		t.Fatal(err)
	}
	if visible, _ := versionDirs(t, "keep", "unmanaged"); len(visible) != 3 {
		t.Fatalf("unmanaged module pruned: %v", visible)
	}
}

func TestKeepVersionsLeavesNewsToPruneNews(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	m := Module{Project: "keep", Name: "news", Source: "https://example.invalid/feed", Schedule: "1h", Shape: "news"}
	if err := Add(m); err != nil {
		t.Fatal(err)
	}
	var written []string
	for i := range 4 {
		written = append(written, putVersion(t, m.Project, m.Name, fmt.Sprintf(`{"n":%d}`, i)))
	}
	// Generic retention does not touch news; PutFiles alone keeps every snapshot.
	if visible, _ := versionDirs(t, m.Project, m.Name); len(visible) != 4 {
		t.Fatalf("generic retention pruned news: %v", visible)
	}
	if err := PruneNews(m.Project, m.Name); err != nil {
		t.Fatal(err)
	}
	visible, trash := versionDirs(t, m.Project, m.Name)
	if strings.Join(visible, ",") != strings.Join(written[2:], ",") || len(trash) != 0 {
		t.Fatalf("news prune: visible=%v trash=%v", visible, trash)
	}
}
