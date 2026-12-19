package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tided-io/tided/internal/store"
)

func TestKeepVersionsManifest(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "tided.toml")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("[project]\nname='keep'\n"+body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("[[module]]\nname='a'\nsource='https://example.invalid/a'\nkeep_versions=5\n[[module]]\nname='b'\nsource='https://example.invalid/b'\n")
	m, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Apply(); err != nil {
		t.Fatal(err)
	}
	a, err := store.Get("keep", "a")
	if err != nil || a.KeepVersions != 5 || store.KeepVersionsFor(a) != 5 {
		t.Fatalf("keep_versions did not persist: %+v %v", a, err)
	}
	b, err := store.Get("keep", "b")
	if err != nil || b.KeepVersions != 0 || store.KeepVersionsFor(b) != store.DefaultKeepVersions {
		t.Fatalf("unset keep_versions: %+v %v", b, err)
	}
	for body, want := range map[string]string{
		"[[module]]\nname='z'\nsource='https://example.invalid/z'\nkeep_versions=0\n":                  "at least 1",
		"[[module]]\nname='n'\nsource='https://example.invalid/n'\nkeep_versions=-3\n":                 "at least 1",
		"[[module]]\nname='f'\nsource='https://example.invalid/feed'\nshape='news'\nkeep_versions=4\n": "shape=news",
		"[[module]]\nname='s'\nsource='https://example.invalid/s'\nkeep_versions='10'\n":               "keep_versions",
	} {
		write(body)
		if _, err := Load(path); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("manifest %q: err=%v, want %q", body, err, want)
		}
	}
}
