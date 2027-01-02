package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tided-io/tided/internal/pagecomp"
	"github.com/tided-io/tided/internal/store"
)

func TestWorkerDedupeKeyDistinguishesParsers(t *testing.T) {
	m1 := store.Module{
		Source:  "https://example.org/page",
		Shape:   "components",
		Parsers: []string{"text", "tables"},
	}
	m2 := store.Module{
		Source:  "https://example.org/page",
		Shape:   "components",
		Parsers: []string{"text", "controls", "scripts"},
	}
	if workerDedupeKey(m1) == workerDedupeKey(m2) {
		t.Fatal("dedupe key must distinguish modules with different parsers selections")
	}
	req := workerReqForModule(m1, 1<<20)
	if len(req.Parsers) != 2 || req.Parsers[1] != "tables" {
		t.Fatalf("workerReqForModule parsers = %v", req.Parsers)
	}
}

func captureParseStdout(t *testing.T, args []string) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := parseCommand(args)
	_ = w.Close()
	os.Stdout = old
	out, readErr := io.ReadAll(r)
	_ = r.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(out), runErr
}

func TestParseCommandOfflineAndJSONL(t *testing.T) {
	dir := t.TempDir()
	f1 := filepath.Join(dir, "a.html")
	f2 := filepath.Join(dir, "b.html")
	htmlA := `<!doctype html><html><body><h1>Catalog</h1><table><tr><th>Item</th><th>Note</th></tr><tr><td>Lamp</td><td>Brass</td></tr></table><input type="password" value="never-emit-this"></body></html>`
	htmlB := `<!doctype html><html><body><p>Second page</p></body></html>`
	if err := os.WriteFile(f1, []byte(htmlA), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte(htmlB), 0o644); err != nil {
		t.Fatal(err)
	}

	// Single file with -only text,tables
	out, err := captureParseStdout(t, []string{"-url", "https://mag.example.org/issue", "-only", "text,tables", f1})
	if err != nil {
		t.Fatalf("parseCommand single: %v", err)
	}
	if strings.Contains(out, "never-emit-this") {
		t.Fatal("parseCommand leaked password control value")
	}
	var doc pagecomp.Document
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if doc.Schema != pagecomp.SchemaVersion || len(doc.Tables) != 1 || doc.Coverage.Controls != pagecomp.CoverageNotRequested {
		t.Fatalf("unexpected parsed doc: tables=%d cov=%+v", len(doc.Tables), doc.Coverage)
	}

	// Multi-file JSONL batch
	outBatch, err := captureParseStdout(t, []string{"-jsonl", "-url", "https://mag.example.org/", f1, f2})
	if err != nil {
		t.Fatalf("parseCommand jsonl: %v", err)
	}
	lines := bytes.Split(bytes.TrimSpace([]byte(outBatch)), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("jsonl lines = %d, want 2", len(lines))
	}
	for i, line := range lines {
		var d pagecomp.Document
		if err := json.Unmarshal(line, &d); err != nil {
			t.Fatalf("line %d invalid json: %v", i, err)
		}
		if d.Schema != pagecomp.SchemaVersion {
			t.Fatalf("line %d schema = %q", i, d.Schema)
		}
	}

	// Rejects invalid representation
	if _, err := captureParseStdout(t, []string{"-representation", "bogus", f1}); err == nil {
		t.Fatal("expected error for invalid representation")
	}
}

// A saved page is read in its own encoding, whether it names that itself or the caller does.
func TestParseCommandReadsTheEncodingOfThePage(t *testing.T) {
	const fares = "\xf2\xe0\xf0\xe8\xf4\xfb" // "тарифы" in windows-1251
	path := filepath.Join(t.TempDir(), "fares.html")
	for _, tc := range []struct {
		name, page string
		args       []string
	}{
		{"named by the page", `<meta charset="windows-1251"><h1>` + fares + `</h1>`, nil},
		{"named by the caller", `<h1>` + fares + `</h1>`, []string{"-content-type", "text/html; charset=windows-1251"}},
	} {
		if err := os.WriteFile(path, []byte(tc.page), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := captureParseStdout(t, append(tc.args, path))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var doc pagecomp.Document
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Input.Charset != "windows-1251" || !strings.Contains(out, "тарифы") {
			t.Errorf("%s: charset %q, output %s", tc.name, doc.Input.Charset, out)
		}
	}
}
