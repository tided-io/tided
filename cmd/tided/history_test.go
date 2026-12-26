package main

import (
	"bytes"
	"encoding/json"
	"io"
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

// The command-line history surfaces mark content fetched with a robots.txt check skipped (DR-011).
func TestHistoryCLIMarksOptedOutContent(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	if err := store.Add(store.Module{Project: "demo", Name: "feed", Source: "https://example.com/links", Schedule: "1h", Shape: "links"}); err != nil {
		t.Fatal(err)
	}
	put := func(body, policy string) {
		t.Helper()
		if _, err := store.PutFilesWithMeta("demo", "feed", []store.File{{Path: store.Path, Content: []byte(body), MIMEType: "text/plain"}}, store.PutMeta{RobotsPolicy: policy}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	put("https://example.com/1\nhttps://example.com/2\n", store.RobotsPolicyOptOut)
	put("https://example.com/1\nhttps://example.com/3\n", "")

	run := func(fn func([]string, io.Writer) error, args ...string) string {
		t.Helper()
		var buf bytes.Buffer
		if err := fn(args, &buf); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return buf.String()
	}
	if out := run(versionsCommand, "feed", "-project", "demo"); !strings.Contains(out, "ROBOTS") || strings.Count(out, "operator_opt_out") != 1 || strings.Count(out, "enforced") != 1 {
		t.Errorf("versions table should mark version 1 only:\n%s", out)
	}
	if out := run(versionsCommand, "feed", "-project", "demo", "-json"); strings.Count(out, `"robots_policy": "operator_opt_out"`) != 1 {
		t.Errorf("versions JSON should mark version 1 only:\n%s", out)
	}
	if out := run(diffCommand, "feed", "-project", "demo"); !strings.HasPrefix(out, "(robots_policy=operator_opt_out") || !strings.Contains(out, "-https://example.com/2") {
		t.Errorf("diff text should open with the mark:\n%s", out)
	}
	if out := run(diffCommand, "feed", "-project", "demo", "-json"); !strings.Contains(out, `"robots_policy": "operator_opt_out"`) {
		t.Errorf("diff JSON should carry the mark:\n%s", out)
	}
	if out := run(removalsCommand, "feed", "-project", "demo"); !strings.Contains(out, "ROBOTS") || !strings.Contains(out, "operator_opt_out") {
		t.Errorf("removals table should carry the mark:\n%s", out)
	}
	if out := run(removalsCommand, "feed", "-project", "demo", "-json"); !strings.Contains(out, `"robots_policy": "operator_opt_out"`) {
		t.Errorf("removals JSON should carry the mark:\n%s", out)
	}

	// A module fetched with robots.txt enforced throughout keeps its tables as they were.
	if err := store.Add(store.Module{Project: "demo", Name: "plain", Source: "https://example.com/p", Schedule: "1h", Shape: "links"}); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"https://example.com/1\nhttps://example.com/2\n", "https://example.com/1\n"} {
		if _, err := store.Put("demo", "plain", []byte(body), "text/plain"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, out := range []string{
		run(versionsCommand, "plain", "-project", "demo"),
		run(diffCommand, "plain", "-project", "demo"),
		run(removalsCommand, "plain", "-project", "demo"),
		run(removalsCommand, "plain", "-project", "demo", "-json"),
	} {
		if strings.Contains(out, "ROBOTS") || strings.Contains(out, "robots_policy") {
			t.Errorf("an enforced module shows a robots mark:\n%s", out)
		}
	}
}
