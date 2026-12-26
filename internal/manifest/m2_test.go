package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tided-io/tided/internal/store"
)

func TestManifestM2FieldsAndApply(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	content := `[project]
name = "m2-manifest"

[[module]]
name = "docs"
source = "https://example.invalid/docs/index.html"
shape = "pages"
schedule = "6h"
render = true
max_pages = 40
host_interval = "250ms"
max_concurrent = 2
include = ["^/docs/"]
exclude = ["\\.pdf$"]
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	m, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	mods, err := m.Apply()
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(mods) != 1 {
		t.Fatalf("expected 1 module, got %d", len(mods))
	}
	got, err := store.Get("m2-manifest", "docs")
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.Shape != "pages" || !got.Render || got.MaxPages != 40 || got.HostInterval != "250ms" || got.MaxConcurrent != 2 {
		t.Fatalf("M2 fields not persisted: %+v", got)
	}
	if len(got.Include) != 1 || got.Include[0] != "^/docs/" || len(got.Exclude) != 1 || got.Exclude[0] != `\.pdf$` {
		t.Fatalf("include/exclude not persisted: %+v", got)
	}
}

func TestManifestM2ValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		snippet string
		wantErr string
	}{
		{
			name:    "non-http pages source",
			snippet: `source = "./docs"` + "\n" + `shape = "pages"`,
			wantErr: "http(s) source",
		},
		{
			name:    "bad host_interval",
			snippet: `source = "https://example.invalid/docs"` + "\n" + `shape = "pages"` + "\n" + `host_interval = "soon"`,
			wantErr: "host_interval",
		},
		{
			name:    "negative host_interval",
			snippet: `source = "https://example.invalid/docs"` + "\n" + `shape = "pages"` + "\n" + `host_interval = "-5s"`,
			wantErr: "host_interval",
		},
		{
			name:    "negative max_pages",
			snippet: `source = "https://example.invalid/docs"` + "\n" + `shape = "pages"` + "\n" + `max_pages = -1`,
			wantErr: "max_pages",
		},
		{
			name:    "negative max_concurrent",
			snippet: `source = "https://example.invalid/docs"` + "\n" + `shape = "pages"` + "\n" + `max_concurrent = -2`,
			wantErr: "max_concurrent",
		},
		{
			name:    "invalid include regex",
			snippet: `source = "https://example.invalid/docs"` + "\n" + `shape = "pages"` + "\n" + `include = ["[unclosed"]`,
			wantErr: "include regex",
		},
		{
			name:    "invalid exclude regex",
			snippet: `source = "https://example.invalid/docs"` + "\n" + `shape = "pages"` + "\n" + `exclude = ["(unclosed"]`,
			wantErr: "exclude regex",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), FileName)
			tomlText := "[project]\nname = \"bad\"\n\n[[module]]\nname = \"m\"\n" + tc.snippet + "\n"
			if err := os.WriteFile(p, []byte(tomlText), 0o644); err != nil {
				t.Fatalf("write manifest: %v", err)
			}
			_, err := Load(p)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestManifestRefusesWebSourcesTheKeeperCannotParse(t *testing.T) {
	for _, src := range []string{
		"https://@example.org/private/x",
		"https://user:pw@example.org/private/x",
		"https://example.org/private/x#%zz",
		"https://exa%6dple.org/private/x",
		"ftp://example.org/x",
	} {
		dir := t.TempDir()
		body := "[project]\nname = \"p\"\n\n[[module]]\nname = \"m\"\nsource = \"" + src + "\"\nschedule = \"1h\"\nshape = \"page\"\ndriver = \"cdp\"\n"
		if err := os.WriteFile(filepath.Join(dir, FileName), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := Load(filepath.Join(dir, FileName))
		if err == nil || !strings.Contains(err.Error(), "needs an http(s) source") {
			t.Errorf("Load with source %q: err = %v, want a source refusal", src, err)
		}
	}
}
