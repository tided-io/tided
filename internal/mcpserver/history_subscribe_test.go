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

func TestMCPVersionsHistoricalReadDiffRemovalsAndExposureFence(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	mod := store.Module{
		Project:  "demo",
		Name:     "feedlinks",
		Source:   "https://example.com/links",
		Schedule: "1h",
		Shape:    "links",
		Exposure: "structured",
	}
	if err := store.Add(mod); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := store.PutFiles("demo", "feedlinks", []store.File{
		{Path: store.Path, Content: []byte("https://example.com/a\nhttps://example.com/b\n"), MIMEType: "text/plain"},
		{Path: "raw.html", Content: []byte("<p>secret raw prose v1</p>"), MIMEType: "text/html"},
	}); err != nil {
		t.Fatalf("PutFiles v1: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	between := time.Now().UTC()
	time.Sleep(5 * time.Millisecond)
	if _, err := store.PutFiles("demo", "feedlinks", []store.File{
		{Path: store.Path, Content: []byte("https://example.com/a\nhttps://example.com/c\n"), MIMEType: "text/plain"},
		{Path: "raw.html", Content: []byte("<p>secret raw prose v2</p>"), MIMEType: "text/html"},
	}); err != nil {
		t.Fatalf("PutFiles v2: %v", err)
	}

	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	srv := newServerWithOptions("demo", envelope.FramingDelimited, 20*time.Millisecond)
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("srv.Connect: %v", err)
	}
	defer ss.Close()
	cli := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0"}, nil)
	cs, err := cli.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("cli.Connect: %v", err)
	}
	defer cs.Close()

	// 1. tided_versions lists 2 versions newest-first.
	vres, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "tided_versions", Arguments: map[string]any{"module": "feedlinks"}})
	if err != nil {
		t.Fatalf("tided_versions: %v", err)
	}
	vtext := vres.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(vtext, `"version": 2`) || !strings.Contains(vtext, `"version": 1`) {
		t.Fatalf("unexpected tided_versions output:\n%s", vtext)
	}

	// 2. tided_read with as_of reads v1 (containing example.com/b) in DR-008 delimited fence.
	rres, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "tided_read", Arguments: map[string]any{
		"module": "feedlinks",
		"as_of":  between.Format(time.RFC3339Nano),
	}})
	if err != nil || len(rres.Content) != 2 {
		t.Fatalf("tided_read(as_of): err=%v blocks=%d", err, len(rres.Content))
	}
	body := rres.Content[1].(*mcp.TextContent).Text
	if !strings.Contains(body, "example.com/b") || strings.Contains(body, "example.com/c") {
		t.Fatalf("expected v1 content in as_of read, got:\n%s", body)
	}

	// 3. tided_diff returns fenced unified diff showing -b / +c.
	dres, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "tided_diff", Arguments: map[string]any{"module": "feedlinks"}})
	if err != nil || len(dres.Content) != 2 {
		t.Fatalf("tided_diff: err=%v blocks=%d", err, len(dres.Content))
	}
	var diffMeta map[string]any
	if err := json.Unmarshal([]byte(dres.Content[0].(*mcp.TextContent).Text), &diffMeta); err != nil {
		t.Fatalf("unmarshal diff meta: %v", err)
	}
	if diffMeta["framing"] != envelope.FramingDelimited || diffMeta["delimiter_id"] == "" {
		t.Fatalf("expected delimited diff meta, got %+v", diffMeta)
	}
	diffBody := dres.Content[1].(*mcp.TextContent).Text
	if !strings.Contains(diffBody, "-https://example.com/b") || !strings.Contains(diffBody, "+https://example.com/c") {
		t.Fatalf("unexpected diff body:\n%s", diffBody)
	}

	// 4. DR-008 Layer 2 fence: tided_diff on raw.html with exposure=structured refuses!
	refRes, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "tided_diff", Arguments: map[string]any{
		"module": "feedlinks",
		"path":   "raw.html",
	}})
	if err != nil {
		t.Fatalf("tided_diff(raw.html): %v", err)
	}
	refText := refRes.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(refText, `"refused": "exposure_structured"`) || strings.Contains(refText, "secret raw prose") {
		t.Fatalf("expected exposure_structured refusal on raw.html diff, got:\n%s", refText)
	}

	// 5. tided_removals reports the removed link inside a DR-008 fence.
	remRes, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "tided_removals", Arguments: map[string]any{"module": "feedlinks"}})
	if err != nil || len(remRes.Content) != 2 {
		t.Fatalf("tided_removals: err=%v blocks=%d", err, len(remRes.Content))
	}
	if !strings.Contains(remRes.Content[1].(*mcp.TextContent).Text, "https://example.com/b") {
		t.Fatalf("expected removed link in tided_removals:\n%s", remRes.Content[1].(*mcp.TextContent).Text)
	}
}

func TestMCPResourceSubscribePushesUpdateNotification(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	mod := store.Module{
		Project:  "demo",
		Name:     "live",
		Source:   "https://example.com/live",
		Schedule: "1h",
		Shape:    "links",
		Exposure: "structured",
	}
	if err := store.Add(mod); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := store.Put("demo", "live", []byte("https://example.com/v1\n"), "text/plain"); err != nil {
		t.Fatalf("Put v1: %v", err)
	}

	updatedCh := make(chan string, 4)
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	srv := newServerWithOptions("demo", envelope.FramingDelimited, 20*time.Millisecond)
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("srv.Connect: %v", err)
	}
	defer ss.Close()

	cli := mcp.NewClient(&mcp.Implementation{Name: "sub-client", Version: "1.0"}, &mcp.ClientOptions{
		ResourceUpdatedHandler: func(ctx context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
			if req != nil && req.Params != nil {
				updatedCh <- req.Params.URI
			}
		},
	})
	cs, err := cli.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("cli.Connect: %v", err)
	}
	defer cs.Close()

	// Verify SubscribeHandler itself fails closed on withheld raw.html (legacy resources/subscribe path).
	rawWatcher := newResourceWatcher(srv, &resourceSync{srv: srv, project: "demo", defaultFraming: envelope.FramingDelimited, have: map[string]string{}}, "demo", 20*time.Millisecond)
	if err := rawWatcher.Subscribe(ctx, &mcp.SubscribeRequest{Params: &mcp.SubscribeParams{URI: "tided://demo/live/raw.html"}}); err == nil {
		t.Fatalf("expected error subscribing to withheld raw.html on exposure=structured")
	}

	// Subscribing via client to withheld raw.html must never deliver update notifications.
	rawURI := "tided://demo/live/raw.html"
	_ = cs.Subscribe(ctx, &mcp.SubscribeParams{URI: rawURI})

	uri := "tided://demo/live/index"
	if err := cs.Subscribe(ctx, &mcp.SubscribeParams{URI: uri}); err != nil {
		t.Fatalf("Subscribe(%s): %v", uri, err)
	}

	// Simulate daemon writing v2 (both index and raw.html change).
	time.Sleep(5 * time.Millisecond)
	if _, err := store.PutFiles("demo", "live", []store.File{
		{Path: store.Path, Content: []byte("https://example.com/v2\n"), MIMEType: "text/plain"},
		{Path: "raw.html", Content: []byte("<p>updated raw</p>"), MIMEType: "text/html"},
	}); err != nil {
		t.Fatalf("PutFiles v2: %v", err)
	}

	select {
	case gotURI := <-updatedCh:
		if gotURI != uri {
			t.Fatalf("got notification URI %q, want %q (must never notify withheld raw.html)", gotURI, uri)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for notifications/resources/updated")
	}
	select {
	case extra := <-updatedCh:
		if extra == rawURI {
			t.Fatalf("received forbidden notification for withheld raw.html")
		}
	case <-time.After(80 * time.Millisecond):
	}

	// Unsubscribe stops further notifications.
	if err := cs.Unsubscribe(ctx, &mcp.UnsubscribeParams{URI: uri}); err != nil {
		t.Fatalf("Unsubscribe: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, err := store.Put("demo", "live", []byte("https://example.com/v3\n"), "text/plain"); err != nil {
		t.Fatalf("Put v3: %v", err)
	}
	select {
	case gotURI := <-updatedCh:
		t.Fatalf("unexpected notification after Unsubscribe: %q", gotURI)
	case <-time.After(120 * time.Millisecond):
	}
}
