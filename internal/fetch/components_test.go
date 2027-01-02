package fetch

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/tided-io/tided/internal/pagecomp"
)

func TestShapeWithContextComponents(t *testing.T) {
	body := []byte(`<html><body><h1>API v3</h1><table><tr><th>Model</th><th>Context</th></tr><tr><td>alpha</td><td>128k</td></tr></table><input type="password" value="pw-hidden"><script>fetch("https://api.example.org/v3");</script></body></html>`)

	out, mime, err := ShapeWithContext(context.Background(), "components", body, "", "text/html; charset=utf-8", "https://docs.example.org/ref", false, nil)
	if err != nil {
		t.Fatalf("ShapeWithContext http_html: %v", err)
	}
	if mime != "application/json" {
		t.Fatalf("mime = %q, want application/json", mime)
	}
	var doc pagecomp.Document
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if doc.Schema != pagecomp.SchemaVersion || doc.Input.Representation != pagecomp.RepHTTPHTML || len(doc.Tables) != 1 || len(doc.Controls) != 1 || len(doc.Scripts) != 1 {
		t.Fatalf("unexpected doc: schema=%q rep=%q tables=%d controls=%d scripts=%d", doc.Schema, doc.Input.Representation, len(doc.Tables), len(doc.Controls), len(doc.Scripts))
	}

	// Rendered DOM sets representation=rendered_dom and honors parser module filtering.
	out2, _, err := ShapeWithContext(context.Background(), "components", body, "", "text/html", "https://docs.example.org/ref", true, []string{"text", "tables"})
	if err != nil {
		t.Fatalf("ShapeWithContext rendered_dom: %v", err)
	}
	var doc2 pagecomp.Document
	if err := json.Unmarshal(out2, &doc2); err != nil {
		t.Fatalf("unmarshal doc2: %v", err)
	}
	if doc2.Input.Representation != pagecomp.RepRenderedDOM {
		t.Fatalf("representation = %q, want rendered_dom", doc2.Input.Representation)
	}
	if doc2.Coverage.Controls != pagecomp.CoverageNotRequested || doc2.Coverage.Scripts != pagecomp.CoverageNotRequested || len(doc2.Tables) != 1 {
		t.Fatalf("filtered modules mismatch: cov=%+v tables=%d", doc2.Coverage, len(doc2.Tables))
	}

	// Non-HTML response marks unsupported cleanly rather than fabricating HTML components.
	out3, mime3, err := ShapeWithContext(context.Background(), "components", []byte(`{"ok":true}`), "", "application/json", "https://docs.example.org/data.json", false, nil)
	if err != nil || mime3 != "application/json" {
		t.Fatalf("non-HTML err=%v mime=%q", err, mime3)
	}
	var doc3 pagecomp.Document
	if err := json.Unmarshal(out3, &doc3); err != nil {
		t.Fatalf("unmarshal doc3: %v", err)
	}
	if doc3.Coverage.Status != pagecomp.CoverageUnsupported || len(doc3.Components) != 0 {
		t.Fatalf("expected unsupported non-HTML doc, got %+v", doc3.Coverage)
	}

	// Context cancellation fails closed.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := ShapeWithContext(ctx, "components", body, "", "text/html", "https://docs.example.org/", false, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err = %v, want context.Canceled", err)
	}
}
