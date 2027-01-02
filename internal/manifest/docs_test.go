package manifest

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The settings files the documents show are ones TIDED takes.
func TestTheSettingsInTheDocumentsLoad(t *testing.T) {
	blocks := regexp.MustCompile("(?s)```toml\n(.*?)```")
	for doc, atLeast := range map[string]int{"docs/DESIGN.md": 4, "docs/user/kept-sources.md": 3} {
		b, err := os.ReadFile(filepath.Join("..", "..", doc))
		if err != nil {
			t.Fatal(err)
		}
		var all strings.Builder
		for _, m := range blocks.FindAllStringSubmatch(string(b), -1) {
			all.WriteString(m[1] + "\n")
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "tided.toml")
		if err := os.WriteFile(path, []byte(all.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, "docs"), 0o755); err != nil { // one of them keeps this folder
			t.Fatal(err)
		}
		m, err := Load(path)
		if err != nil {
			t.Errorf("%s: %v", doc, err)
		} else if len(m.Modules) < atLeast {
			t.Errorf("%s shows %d modules, want %d or more", doc, len(m.Modules), atLeast)
		}
	}
}
