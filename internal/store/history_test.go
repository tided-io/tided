package store

import (
	"strings"
	"testing"
	"time"
)

func TestVersionsHistoricalReadDiffAndRemovals(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	mod := Module{
		Project:  "demo",
		Name:     "watch",
		Source:   "https://example.com/links",
		Schedule: "1h",
		Shape:    "links",
	}
	if err := Add(mod); err != nil {
		t.Fatalf("Add: %v", err)
	}

	if _, err := Put("demo", "watch", []byte("https://example.com/a\nhttps://example.com/b\nhttps://example.com/c\n"), "text/plain"); err != nil {
		t.Fatalf("Put v1: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	between := time.Now().UTC()
	time.Sleep(5 * time.Millisecond)

	if _, err := Put("demo", "watch", []byte("https://example.com/a\nhttps://example.com/c\nhttps://example.com/d\n"), "text/plain"); err != nil {
		t.Fatalf("Put v2: %v", err)
	}

	vers, err := ListVersions("demo", "watch", 10)
	if err != nil {
		t.Fatalf("ListVersions: %v", err)
	}
	if len(vers) != 2 || vers[0].Version != 2 || vers[1].Version != 1 {
		t.Fatalf("expected newest-first [2, 1], got %+v", vers)
	}

	// Point-in-time as_of lookup resolves v1 cleanly.
	resolved, err := ResolveVersionAt("demo", "watch", between)
	if err != nil || resolved.Version != 1 {
		t.Fatalf("ResolveVersionAt(between) = %+v, %v; want version 1", resolved, err)
	}
	oldContent, _, _, err := ReadVersion("demo", "watch", 1, "")
	if err != nil || !strings.Contains(string(oldContent), "example.com/b") {
		t.Fatalf("ReadVersion(1) = %q, %v", string(oldContent), err)
	}

	// Stdlib unified diff defaults to previous -> latest.
	diff, err := DiffVersions("demo", "watch", 0, 0, "", 0)
	if err != nil {
		t.Fatalf("DiffVersions: %v", err)
	}
	if !diff.Changed || diff.FromVersion != 1 || diff.ToVersion != 2 || diff.RemovedLines != 1 || diff.AddedLines != 1 {
		t.Fatalf("unexpected diff summary: %+v", diff)
	}
	if !strings.Contains(diff.Diff, "-https://example.com/b") || !strings.Contains(diff.Diff, "+https://example.com/d") {
		t.Fatalf("unexpected unified diff body:\n%s", diff.Diff)
	}

	// Removals log captured the dropped link deterministically.
	rems, err := ListRemovals("demo", "watch", 20)
	if err != nil {
		t.Fatalf("ListRemovals: %v", err)
	}
	if len(rems) != 1 || rems[0].Kind != "link" || rems[0].Item != "https://example.com/b" || rems[0].Version != 2 {
		t.Fatalf("unexpected removals: %+v", rems)
	}
}
