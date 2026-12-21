package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tided-io/tided/internal/store"
)

func TestVersionsDiffAndRemovalsCLI(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	mod := store.Module{
		Project:  "demo",
		Name:     "feed",
		Source:   "https://example.com/links",
		Schedule: "1h",
		Shape:    "links",
	}
	if err := store.Add(mod); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := store.Put("demo", "feed", []byte("https://example.com/1\nhttps://example.com/2\n"), "text/plain"); err != nil {
		t.Fatalf("Put v1: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, err := store.Put("demo", "feed", []byte("https://example.com/1\nhttps://example.com/3\n"), "text/plain"); err != nil {
		t.Fatalf("Put v2: %v", err)
	}

	var vbuf bytes.Buffer
	if err := versionsCommand([]string{"feed", "-project", "demo", "-json"}, &vbuf); err != nil {
		t.Fatalf("versionsCommand: %v", err)
	}
	var vers []store.VersionSummary
	if err := json.Unmarshal(vbuf.Bytes(), &vers); err != nil || len(vers) != 2 {
		t.Fatalf("unexpected versions JSON: %v %s", err, vbuf.String())
	}

	var dbuf bytes.Buffer
	if err := diffCommand([]string{"feed", "-project", "demo"}, &dbuf); err != nil {
		t.Fatalf("diffCommand: %v", err)
	}
	if !strings.Contains(dbuf.String(), "-https://example.com/2") || !strings.Contains(dbuf.String(), "+https://example.com/3") {
		t.Fatalf("unexpected diff output:\n%s", dbuf.String())
	}

	var rbuf bytes.Buffer
	if err := removalsCommand([]string{"feed", "-project", "demo", "-json"}, &rbuf); err != nil {
		t.Fatalf("removalsCommand: %v", err)
	}
	var rems []store.RemovalRecord
	if err := json.Unmarshal(rbuf.Bytes(), &rems); err != nil || len(rems) != 1 || rems[0].Item != "https://example.com/2" {
		t.Fatalf("unexpected removals JSON: %v %s", err, rbuf.String())
	}
}
