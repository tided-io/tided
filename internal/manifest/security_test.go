package manifest

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tided-io/tided/internal/store"
)

func TestManifestRejectsUnknownKeysTraversalBadBudgetAndEscapingFolder(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()

	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name: "typo exposure key fails closed",
			content: `
[project]
name = "okproj"

[[module]]
name = "feed"
source = "https://example.org/feed.xml"
expousre = "structured"
`,
			wantErr: "unknown manifest option",
		},
		{
			name: "unknown root key fails closed",
			content: `
bogus = true
[project]
name = "okproj"
[[module]]
name = "feed"
source = "https://example.org/feed.xml"
`,
			wantErr: "unknown manifest option",
		},
		{
			name: "project path traversal blocked",
			content: `
[project]
name = "../escape"
[[module]]
name = "feed"
source = "https://example.org/feed.xml"
`,
			wantErr: "invalid identifier",
		},
		{
			name: "module path traversal blocked",
			content: `
[project]
name = "okproj"
[[module]]
name = "../../escape"
source = "https://example.org/feed.xml"
`,
			wantErr: "invalid identifier",
		},
		{
			name: "bad budget size fails on load",
			content: `
[project]
name = "okproj"
[budget]
bytes_per_fetch = "not-a-size"
[[module]]
name = "feed"
source = "https://example.org/feed.xml"
`,
			wantErr: "budget:",
		},
		{
			name: "folder escaping manifest dir via .. blocked",
			content: `
[project]
name = "okproj"
[[module]]
name = "leak"
shape = "folder"
source = ".."
`,
			wantErr: "escapes manifest directory",
		},
		{
			name: "folder escaping manifest dir via absolute path blocked",
			content: `
[project]
name = "okproj"
[[module]]
name = "leak"
shape = "folder"
source = "` + filepath.ToSlash(outside) + `"
`,
			wantErr: "escapes manifest directory",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, "tided.toml")
			if err := os.WriteFile(p, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := Load(p)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Load() err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}

	if runtime.GOOS != "windows" {
		symDir := filepath.Join(dir, "symdocs")
		if err := os.Symlink(outside, symDir); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, "tided.toml")
		if err := os.WriteFile(p, []byte(`
[project]
name = "okproj"
[[module]]
name = "symleak"
shape = "folder"
source = "./symdocs"
`), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "escapes manifest directory") {
			t.Fatalf("symlinked folder outside manifest dir: err = %v, want escape error", err)
		}
	}
}

// The scratch project holds pages read through `tided mcp -fetch` and is pruned by that tool
// (DR-012 item 6). A manifest cannot declare modules in it, by name or by directory name.
func TestManifestRefusesTheScratchProject(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	body := "[[module]]\nname = \"docs\"\nsource = \"https://example.org/docs\"\n"

	named := filepath.Join(t.TempDir(), "tided.toml")
	if err := os.WriteFile(named, []byte("[project]\nname = \""+store.ScratchProject+"\"\n\n"+body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(named); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("a manifest naming the scratch project loaded: %v", err)
	}

	dir := filepath.Join(t.TempDir(), store.ScratchProject)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	byDir := filepath.Join(dir, "tided.toml")
	if err := os.WriteFile(byDir, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(byDir); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("a manifest in a directory named like the scratch project loaded: %v", err)
	}
	if mods, _ := store.List(store.ScratchProject); len(mods) != 0 {
		t.Fatalf("a refused manifest stored %d modules", len(mods))
	}
}
