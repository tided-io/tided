package store

import (
	"strings"
	"testing"
)

// A web module is kept only when the keeper can read its source as a web address (DR-011): the
// store is where every writer of modules arrives, so this is where an unreadable one is refused.
func TestAddRefusesWebSourcesTheKeeperCannotParse(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	for i, src := range []string{
		"https://example.org/private/x#%zz",
		"https://@example.org/private/x",
		"https://user:pw@example.org/private/x",
		"https://exa%6dple.org/private/x",
		`https://example.org\private\x`,
		"http://@169.254.169.254/latest/meta-data",
		"ftp://example.org/x",
		"example.org/x",
	} {
		for _, shape := range []string{"page", "pages", "raw", "feed", "json", "links", "components"} {
			m := Module{Project: "p", Name: "m" + string(rune('a'+i)) + shape, Source: src, Schedule: "1h", Shape: shape}
			if err := Add(m); err == nil || !strings.Contains(err.Error(), "source:") {
				t.Errorf("Add(%s %q) = %v, want a source refusal", shape, src, err)
			}
			if err := AddBatch([]Module{m}); err == nil {
				t.Errorf("AddBatch(%s %q) = nil, want a source refusal", shape, src)
			}
		}
	}
	if got, err := List("p"); err != nil || len(got) != 0 {
		t.Fatalf("refused modules were stored: %+v (%v)", got, err)
	}
	if err := Add(Module{Project: "p", Name: "ok", Source: "https://example.org/public/../docs/", Schedule: "1h", Shape: "page"}); err != nil {
		t.Fatalf("clean web source: %v", err)
	}
	if err := Add(Module{Project: "p", Name: "dir", Source: "notes", Schedule: "1h", Shape: "folder"}); err != nil {
		t.Fatalf("a folder module keeps its own source rule: %v", err)
	}
}
