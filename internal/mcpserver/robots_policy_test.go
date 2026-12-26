package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tided-io/tided/internal/envelope"
	"github.com/tided-io/tided/internal/store"
)

// Content fetched with a robots.txt check skipped is marked on every MCP surface that returns
// its text: the read envelope (for the version served), the grep header, the diff and the
// removal records (DR-011).
func TestMCPMarksOptedOutContentOnEverySurface(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	if err := store.Add(store.Module{Project: "demo", Name: "links", Source: "https://example.com/links", Schedule: "1h", Shape: "links"}); err != nil {
		t.Fatal(err)
	}
	put := func(body, policy string) {
		t.Helper()
		if _, err := store.PutFilesWithMeta("demo", "links", []store.File{{Path: store.Path, Content: []byte(body), MIMEType: "text/plain"}}, store.PutMeta{RobotsPolicy: policy}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	put("https://example.com/a\nhttps://example.com/b\n", store.RobotsPolicyOptOut) // version 1: opted out
	put("https://example.com/a\nhttps://example.com/c\n", "")                       // version 2: robots.txt enforced

	ctx := context.Background()
	for _, framing := range []string{envelope.FramingDelimited, envelope.FramingNone} {
		cs, done := connectInMemory(t, "demo", "robots-test")
		call := func(tool string, args map[string]any) []string {
			t.Helper()
			if tool != "tided_versions" { // the versions list returns no source text and takes no framing
				args["framing"] = framing
			}
			res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
			if err != nil {
				t.Fatalf("%s: %v", tool, err)
			}
			return toolBlocks(t, res)
		}
		policyOf := func(metaJSON string) string {
			t.Helper()
			var meta map[string]any
			if err := json.Unmarshal([]byte(metaJSON), &meta); err != nil {
				t.Fatalf("decode %q: %v", metaJSON, err)
			}
			p, _ := meta["robots_policy"].(string)
			return p
		}

		// The newest version was fetched with robots.txt enforced: unmarked.
		if got := policyOf(call("tided_read", map[string]any{"module": "links"})[0]); got != "" {
			t.Errorf("[%s] read of the newest version: robots_policy=%q, want none", framing, got)
		}
		if got := policyOf(call("tided_read", map[string]any{"module": "links", "version": 2})[0]); got != "" {
			t.Errorf("[%s] read of version 2: robots_policy=%q, want none", framing, got)
		}
		// Version 1 was fetched under the opt-out: marked, whatever the module's newest state says.
		if got := policyOf(call("tided_read", map[string]any{"module": "links", "version": 1})[0]); got != store.RobotsPolicyOptOut {
			t.Errorf("[%s] read of version 1: robots_policy=%q, want the mark", framing, got)
		}
		if got := call("tided_versions", map[string]any{"module": "links"})[0]; strings.Count(got, `"robots_policy": "operator_opt_out"`) != 1 {
			t.Errorf("[%s] versions list should mark exactly version 1:\n%s", framing, got)
		}
		// The diff shows text of version 1, and the removal record is an item of version 1.
		if got := policyOf(call("tided_diff", map[string]any{"module": "links"})[0]); got != store.RobotsPolicyOptOut {
			t.Errorf("[%s] diff: robots_policy=%q, want the mark", framing, got)
		}
		rem := call("tided_removals", map[string]any{"module": "links"})
		if joined := strings.Join(rem, "\n"); !strings.Contains(joined, "https://example.com/b") || !strings.Contains(joined, "operator_opt_out") {
			t.Errorf("[%s] removals should carry the mark:\n%s", framing, joined)
		}
		// Grep searches the newest version, which is unmarked.
		if got := strings.Join(call("tided_grep", map[string]any{"module": "links", "pattern": "example"}), "\n"); strings.Contains(got, "robots_policy") {
			t.Errorf("[%s] grep of an enforced version is marked:\n%s", framing, got)
		}
		done()
	}

	// The same bytes confirmed under the opt-out: the newest version, and a grep of it, are marked.
	put("https://example.com/a\nhttps://example.com/c\n", store.RobotsPolicyOptOut)
	for _, framing := range []string{envelope.FramingDelimited, envelope.FramingNone} {
		cs, done := connectInMemory(t, "demo", "robots-test")
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "tided_grep", Arguments: map[string]any{"module": "links", "pattern": "example", "framing": framing}})
		if err != nil {
			t.Fatal(err)
		}
		if got := toolBlocks(t, res)[0]; !strings.Contains(got, "operator_opt_out") {
			t.Errorf("[%s] grep of opted-out content is unmarked:\n%s", framing, got)
		}
		res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "tided_read", Arguments: map[string]any{"module": "links", "framing": framing}})
		if err != nil {
			t.Fatal(err)
		}
		if got := toolBlocks(t, res)[0]; !strings.Contains(got, `"robots_policy": "operator_opt_out"`) {
			t.Errorf("[%s] read of opted-out content is unmarked:\n%s", framing, got)
		}
		done()
	}
}
