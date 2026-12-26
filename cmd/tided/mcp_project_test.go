package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMCPProjectResolution(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	withManifest := t.TempDir()
	if err := os.WriteFile(filepath.Join(withManifest, "tided.toml"), []byte("[project]\nname = \"from-manifest\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(withManifest, "a", "b")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(t.TempDir(), "bare-dir")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		dir      string
		explicit bool
		project  string
		fallback string
		want     string
	}{
		{"-project wins over a manifest", nested, true, "forced", "notes", "forced"},
		{"a manifest found upward wins over the default", nested, false, "ignored", "notes", "from-manifest"},
		{"the default serves a directory without a manifest", bare, false, "ignored", "notes", "notes"},
		{"the directory name is last", bare, false, "ignored", "", "bare-dir"},
	} {
		got, err := mcpProject(tc.dir, tc.explicit, tc.project, tc.fallback)
		if err != nil || got != tc.want {
			t.Errorf("%s: %q, %v, want %q", tc.name, got, err, tc.want)
		}
	}
	if _, err := mcpProject(bare, false, "", "../escape"); err == nil {
		t.Error("an invalid -default-project was accepted")
	}
}
