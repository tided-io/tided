package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func addPage(t *testing.T, project, name, source, body string) {
	t.Helper()
	if err := Add(Module{Project: project, Name: name, Source: source, Schedule: "1h", Shape: "page"}); err != nil {
		t.Fatalf("add %s/%s: %v", project, name, err)
	}
	if _, err := Put(project, name, []byte(body), "text/markdown"); err != nil {
		t.Fatalf("put %s/%s: %v", project, name, err)
	}
}

func names(mods []Module) string {
	var out []string
	for _, m := range mods {
		out = append(out, m.Project+"/"+m.Name)
	}
	return strings.Join(out, " ")
}

func TestRemoveDeletesAModuleAndLeavesItsNeighbours(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	addPage(t, "p", "keep", "https://example.org/keep", "kept")
	addPage(t, "p", "drop", "https://example.org/drop", "dropped")
	// List once so the catalog cache exists and has to be dropped by the removal.
	if mods, _ := List("p"); names(mods) != "p/drop p/keep" {
		t.Fatalf("before: %s", names(mods))
	}

	if err := Remove("p", "drop"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if mods, _ := List("p"); names(mods) != "p/keep" {
		t.Fatalf("after: %s, want p/keep", names(mods))
	}
	entries, _ := os.ReadDir(filepath.Join(Root(), "modules", "p"))
	for _, e := range entries {
		if e.Name() != "keep" {
			t.Fatalf("project directory still holds %q", e.Name())
		}
	}
	if _, err := Get("p", "drop"); err == nil {
		t.Fatal("the removed module still resolves")
	}
	if _, _, err := Latest("p", "drop"); err == nil {
		t.Fatal("the removed module still has content")
	}
	if b, _, err := Latest("p", "keep"); err != nil || string(b) != "kept" {
		t.Fatalf("neighbour: %q, %v", b, err)
	}

	// The same source can be declared again under the same name afterwards.
	addPage(t, "p", "drop", "https://example.org/other", "again")
	if b, _, err := Latest("p", "drop"); err != nil || string(b) != "again" {
		t.Fatalf("re-added: %q, %v", b, err)
	}
	if st := GetState("p", "drop"); st.Versions != 1 {
		t.Fatalf("re-added module carries %d versions, want 1", st.Versions)
	}
}

func TestRemoveOfAMissingModuleIsNotAnError(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	if err := Remove("p", "absent"); err != nil {
		t.Fatalf("remove of a module that was never added: %v", err)
	}
	if _, err := os.Stat(filepath.Join(Root(), "modules", "p", "absent")); !os.IsNotExist(err) {
		t.Fatalf("remove created the module directory: %v", err)
	}
	for _, bad := range []string{"..", "a/b", ".hidden", ""} {
		if err := Remove("p", bad); err == nil {
			t.Fatalf("Remove accepted the module name %q", bad)
		}
		if err := Remove(bad, "m"); err == nil {
			t.Fatalf("Remove accepted the project name %q", bad)
		}
	}
}

func TestRemoveSweepsAnInterruptedRemovalAndListingSkipsIt(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	addPage(t, "p", "keep", "https://example.org/keep", "kept")
	addPage(t, "p", "half", "https://example.org/half", "half")
	pdir := filepath.Join(Root(), "modules", "p")
	// An interrupted removal: the directory was renamed and its manifest is still inside.
	trash := filepath.Join(pdir, trashPrefix+"half-interrupted")
	if err := os.Rename(filepath.Join(pdir, "half"), trash); err != nil {
		t.Fatal(err)
	}
	invalidateCatalog("p")
	if mods, _ := List("p"); names(mods) != "p/keep" {
		t.Fatalf("a directory being removed is listed: %s", names(mods))
	}
	if err := Remove("p", "absent"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(trash); !os.IsNotExist(err) {
		t.Fatalf("the next removal left the interrupted one in place: %v", err)
	}
}
