package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tided-io/tided/internal/envelope"
	"github.com/tided-io/tided/internal/store"
)

func connectInMemory(t *testing.T, project, client string) (*mcp.ClientSession, func()) {
	t.Helper()
	ctx := context.Background()
	srv := NewServer(project)
	cli := mcp.NewClient(&mcp.Implementation{Name: client, Version: "test"}, nil)
	t1, t2 := mcp.NewInMemoryTransports()
	srvSess, err := srv.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatalf("srv.Connect: %v", err)
	}
	cliSess, err := cli.Connect(ctx, t2, nil)
	if err != nil {
		srvSess.Close()
		t.Fatalf("cli.Connect: %v", err)
	}
	return cliSess, func() {
		cliSess.Close()
		srvSess.Close()
	}
}

func toolText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if res.IsError {
		t.Fatalf("unexpected MCP tool error: %+v", res)
	}
	if len(res.Content) == 0 {
		t.Fatalf("empty MCP tool content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected TextContent, got %T", res.Content[0])
	}
	return tc.Text
}

func TestMCPListOmitsZeroTimestampsAndReadReturnsDigestAndBinarySafety(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	proj := "mcptest"

	// Module 1: never fetched (fresh_as_of and changed_since are zero).
	unfetched := store.Module{Project: proj, Name: "pending", Source: "https://example.invalid/pending", Schedule: "1h", Shape: "page"}
	if err := store.Add(unfetched); err != nil {
		t.Fatalf("Add unfetched: %v", err)
	}

	// Module 2: fetched once (text), so changed_since is zero.
	textMod := store.Module{Project: proj, Name: "guide", Source: "https://example.invalid/guide", Schedule: "1h", Shape: "page"}
	if err := store.Add(textMod); err != nil {
		t.Fatalf("Add guide: %v", err)
	}
	body := []byte("alpha line\nbeta revenue procedure\ngamma line\n")
	if _, err := store.Put(proj, "guide", body, "text/plain"); err != nil {
		t.Fatalf("Put guide: %v", err)
	}

	// Module 3: binary PDF module.
	pdfMod := store.Module{Project: proj, Name: "bulletin", Source: "https://example.invalid/rp.pdf", Schedule: "24h", Shape: "raw"}
	if err := store.Add(pdfMod); err != nil {
		t.Fatalf("Add bulletin: %v", err)
	}
	pdfBytes := append([]byte("%PDF-1.7\n"), []byte{0x00, 0x01, 0x02, 0xFF}...)
	if _, err := store.Put(proj, "bulletin", pdfBytes, "application/pdf"); err != nil {
		t.Fatalf("Put bulletin: %v", err)
	}

	sess, closeFn := connectInMemory(t, proj, "test-harness")
	defer closeFn()
	ctx := context.Background()

	// 1. tided_list must never print 0001-01-01T00:00:00Z.
	listRes, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "tided_list", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("tided_list: %v", err)
	}
	listTxt := toolText(t, listRes)
	if strings.Contains(listTxt, "0001-01-01") {
		t.Fatalf("tided_list emitted Go zero timestamp:\n%s", listTxt)
	}
	if !strings.Contains(listTxt, "pending\tsource=https://example.invalid/pending\tfresh_as_of=-\tchanged_since=-") {
		t.Fatalf("unexpected pending line in tided_list:\n%s", listTxt)
	}
	if !strings.Contains(listTxt, "guide\tsource=https://example.invalid/guide") || !strings.Contains(listTxt, "changed_since=-") {
		t.Fatalf("unexpected guide line in tided_list:\n%s", listTxt)
	}

	// 2. tided_read on text module includes sha256, source, content_type.
	readRes, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "tided_read", Arguments: map[string]any{"module": "guide"}})
	if err != nil {
		t.Fatalf("tided_read guide: %v", err)
	}
	var env envelope.Envelope
	if err := json.Unmarshal([]byte(toolText(t, readRes)), &env); err != nil {
		t.Fatalf("unmarshal guide envelope: %v", err)
	}
	sum := sha256.Sum256(body)
	if env.SHA256 != hex.EncodeToString(sum[:]) || env.Source != textMod.Source || env.ContentType != "text/plain" {
		t.Fatalf("missing digest/source/mime in guide envelope: %+v", env)
	}
	if !strings.Contains(env.Content, "beta revenue procedure") {
		t.Fatalf("unexpected guide content: %q", env.Content)
	}

	// 3. tided_read and resources/read on PDF module withhold binary content and keep exact sha256.
	pdfRes, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "tided_read", Arguments: map[string]any{"module": "bulletin"}})
	if err != nil {
		t.Fatalf("tided_read bulletin: %v", err)
	}
	var pdfEnv envelope.Envelope
	if err := json.Unmarshal([]byte(toolText(t, pdfRes)), &pdfEnv); err != nil {
		t.Fatalf("unmarshal pdf envelope: %v", err)
	}
	pdfSum := sha256.Sum256(pdfBytes)
	if !pdfEnv.Binary || pdfEnv.Content != "" || pdfEnv.TokensEstimate != 0 || pdfEnv.SHA256 != hex.EncodeToString(pdfSum[:]) || pdfEnv.Bytes != len(pdfBytes) {
		t.Fatalf("binary PDF envelope invalid: %+v", pdfEnv)
	}

	rr, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: "tided://mcptest/bulletin/index"})
	if err != nil {
		t.Fatalf("resources/read bulletin: %v", err)
	}
	var resEnv envelope.Envelope
	if err := json.Unmarshal([]byte(rr.Contents[0].Text), &resEnv); err != nil {
		t.Fatalf("unmarshal resource envelope: %v", err)
	}
	if !resEnv.Binary || resEnv.SHA256 != hex.EncodeToString(pdfSum[:]) {
		t.Fatalf("resources/read binary envelope invalid: %+v", resEnv)
	}

	// 4. tided_grep on PDF skips raw binary matching cleanly.
	grepPDF, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "tided_grep", Arguments: map[string]any{"module": "bulletin", "pattern": "PDF"}})
	if err != nil {
		t.Fatalf("tided_grep bulletin: %v", err)
	}
	if txt := toolText(t, grepPDF); !strings.Contains(txt, "binary content: application/pdf") {
		t.Fatalf("expected binary skip notice on PDF grep, got: %s", txt)
	}
}

func TestMCPGrepEnforcesBudgetRefusalR15(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	proj := "budgetgrep"
	m := store.Module{Project: proj, Name: "notes", Source: "https://example.invalid/notes", Schedule: "1h", Shape: "page"}
	if err := store.Add(m); err != nil {
		t.Fatalf("Add: %v", err)
	}
	var sb strings.Builder
	for i := 0; i < 30; i++ {
		sb.WriteString("matching-line-payload-for-budget-accounting-test-0123456789\n")
	}
	if _, err := store.Put(proj, "notes", []byte(sb.String()), "text/plain"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := store.PutBudget(proj, store.Budget{TokensPerDay: 50, TokensPerRead: 40}); err != nil {
		t.Fatalf("PutBudget: %v", err)
	}

	sess, closeFn := connectInMemory(t, proj, "hungry-grep")
	defer closeFn()
	ctx := context.Background()

	var refusedEnv *envelope.Envelope
	for i := 0; i < 10; i++ {
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "tided_grep",
			Arguments: map[string]any{"module": "notes", "pattern": "matching-line"},
		})
		if err != nil {
			t.Fatalf("tided_grep iteration %d returned protocol error: %v", i, err)
		}
		txt := toolText(t, res)
		if strings.HasPrefix(strings.TrimSpace(txt), "{") {
			var env envelope.Envelope
			if err := json.Unmarshal([]byte(txt), &env); err == nil && env.Refused != "" {
				refusedEnv = &env
				break
			}
		}
	}
	if refusedEnv == nil {
		t.Fatalf("tided_grep never refused after exceeding tokens_per_day (R-15)")
	}
	if refusedEnv.Refused != "tokens_per_day" || refusedEnv.Content != "" || !refusedEnv.Truncated {
		t.Fatalf("unexpected refusal envelope: %+v", refusedEnv)
	}

	// Independent harness still succeeds, and invalid regex errors do not charge its budget.
	otherSess, otherClose := connectInMemory(t, proj, "fresh-grep")
	defer otherClose()
	for i := 0; i < 10; i++ {
		badRes, err := otherSess.CallTool(ctx, &mcp.CallToolParams{
			Name:      "tided_grep",
			Arguments: map[string]any{"module": "notes", "pattern": "[invalid"},
		})
		if err != nil {
			t.Fatalf("bad regex call %d failed: %v", i, err)
		}
		if txt := toolText(t, badRes); !strings.HasPrefix(txt, "error: bad pattern:") {
			t.Fatalf("expected bad pattern error, got: %s", txt)
		}
	}
	okRes, err := otherSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "tided_grep",
		Arguments: map[string]any{"module": "notes", "pattern": "matching-line"},
	})
	if err != nil {
		t.Fatalf("other harness grep failed: %v", err)
	}
	if txt := toolText(t, okRes); !strings.Contains(txt, "1:matching-line") {
		t.Fatalf("expected matches for independent harness, got: %s", txt)
	}
}

func TestMCPResourceListFollowsStore(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	proj := "livetest"
	add := func(name string) {
		t.Helper()
		m := store.Module{Project: proj, Name: name, Source: "https://example.invalid/" + name, Schedule: "1h", Shape: "page"}
		if err := store.Add(m); err != nil {
			t.Fatalf("Add %s: %v", name, err)
		}
		if _, err := store.Put(proj, name, []byte("body of "+name+"\n"), "text/plain"); err != nil {
			t.Fatalf("Put %s: %v", name, err)
		}
	}
	uris := func(cs *mcp.ClientSession) []string {
		t.Helper()
		res, err := cs.ListResources(context.Background(), nil)
		if err != nil {
			t.Fatalf("ListResources: %v", err)
		}
		var out []string
		for _, r := range res.Resources {
			out = append(out, r.URI)
		}
		return out
	}
	has := func(list []string, want string) bool {
		for _, u := range list {
			if strings.HasPrefix(u, want) {
				return true
			}
		}
		return false
	}

	add("first")
	cs, closeFn := connectInMemory(t, proj, "live-test")
	defer closeFn()
	if l := uris(cs); !has(l, "tided://livetest/first/") || has(l, "tided://livetest/second/") {
		t.Fatalf("initial list = %v", l)
	}

	add("second") // added after the server started
	l := uris(cs)
	if !has(l, "tided://livetest/second/") {
		t.Fatalf("module added later is missing from list: %v", l)
	}
	res, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: l[len(l)-1]})
	if err != nil || len(res.Contents) == 0 {
		t.Fatalf("read of a late resource: %v", err)
	}

	if err := os.RemoveAll(filepath.Join(store.Root(), "modules", proj, "first")); err != nil {
		t.Fatal(err)
	}
	if l := uris(cs); has(l, "tided://livetest/first/") || !has(l, "tided://livetest/second/") {
		t.Fatalf("list after removal = %v", l)
	}
}
