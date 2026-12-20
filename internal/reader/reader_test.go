package reader

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCSVReaderProjectionSortAndCaps(t *testing.T) {
	// Include UTF-8 BOM on first input to verify BOM stripping before header matching.
	raw := append([]byte{0xEF, 0xBB, 0xBF}, []byte("symbol,price,fetched_at\nZZZ,10,2026-12-19T00:00:01Z\nAAA,540,2026-12-19T00:00:02Z\nMMM,99,2026-12-19T00:00:03Z\n")...)
	rawLater := []byte("symbol,price,fetched_at\nZZZ,10,2026-12-19T12:00:01Z\nAAA,540,2026-12-19T12:00:02Z\nMMM,99,2026-12-19T12:00:03Z\n")

	opts := map[string]any{
		"columns": []string{"symbol", "price"},
		"sort_by": "symbol",
	}
	out1, err := Dispatch(context.Background(), "csv", "", Input{Bytes: raw, MIMEType: "text/csv", Options: opts})
	if err != nil {
		t.Fatalf("csv read 1: %v", err)
	}
	out2, err := Dispatch(context.Background(), "csv", "", Input{Bytes: rawLater, MIMEType: "text/csv", Options: opts})
	if err != nil {
		t.Fatalf("csv read 2: %v", err)
	}
	if string(out1.Text) != string(out2.Text) {
		t.Fatalf("noisy dropped column caused diff:\n1=%q\n2=%q", out1.Text, out2.Text)
	}
	want := "symbol,price\nAAA,540\nMMM,99\nZZZ,10\n"
	if string(out1.Text) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out1.Text, want)
	}
	if out1.Truncated || out1.Coverage["rows"] != "complete" {
		t.Fatalf("unexpected truncation/coverage: %+v", out1)
	}

	// Row cap
	capped, err := Dispatch(context.Background(), "csv", "", Input{Bytes: raw, MaxRows: 2, Options: opts})
	if err != nil {
		t.Fatal(err)
	}
	if !capped.Truncated || capped.Coverage["rows"] != "partial" || strings.Contains(string(capped.Text), "ZZZ") {
		t.Fatalf("max_rows cap failed: %+v text=%q", capped, capped.Text)
	}

	// Duplicate header keeps first match consistently across columns and sort_by.
	dupCSV := []byte("id,val,id\n2,a,99\n1,b,88\n")
	dupOut, err := Dispatch(context.Background(), "csv", "", Input{
		Bytes:   dupCSV,
		Options: map[string]any{"columns": []string{"id", "val"}, "sort_by": "id"},
	})
	if err != nil {
		t.Fatalf("duplicate header csv: %v", err)
	}
	if string(dupOut.Text) != "id,val\n1,b\n2,a\n" {
		t.Fatalf("duplicate header did not keep first column match: %q", dupOut.Text)
	}

	// Fail-closed negative cases: non-string columns, multi-char delimiter, header > max_bytes.
	if _, err := Dispatch(context.Background(), "csv", "", Input{
		Bytes:   rawLater,
		Options: map[string]any{"columns": []any{int64(0), int64(1)}},
	}); err == nil {
		t.Fatal("expected non-string columns array to fail closed")
	}
	if _, err := Dispatch(context.Background(), "csv", "", Input{
		Bytes:   rawLater,
		Options: map[string]any{"delimiter": ";;"},
	}); err == nil {
		t.Fatal("expected multi-char delimiter to fail closed")
	}
	if _, err := Dispatch(context.Background(), "csv", "", Input{
		Bytes:    rawLater,
		MaxBytes: 5,
		Options:  opts,
	}); err == nil {
		t.Fatal("expected header exceeding max_bytes to fail closed")
	}
}

func TestJSONSelectReaderPathsAndDeterminism(t *testing.T) {
	raw := []byte(`{"meta":{"noise":"123"},"data":{"expr":"a < b & c > d","price":540,"items":[{"symbol":"AAA","vol":10},{"symbol":"BBB","vol":20}]}}`)
	out, err := Dispatch(context.Background(), "json-select", "", Input{
		Bytes:    raw,
		MIMEType: "application/json",
		Options:  map[string]any{"select": []string{"data.price", "data.expr", "data.items[].symbol", "data.missing"}},
	})
	if err != nil {
		t.Fatalf("json-select: %v", err)
	}
	if strings.Contains(string(out.Text), `\u003c`) {
		t.Fatalf("json-select must not HTML-escape < > &: %s", out.Text)
	}
	var got map[string]any
	if err := json.Unmarshal(out.Text, &got); err != nil {
		t.Fatalf("unmarshal output: %v\n%s", err, out.Text)
	}
	if got["data.price"] != float64(540) {
		t.Fatalf("unexpected price: %v", got["data.price"])
	}
	syms, ok := got["data.items[].symbol"].([]any)
	if !ok || len(syms) != 2 || syms[0] != "AAA" || syms[1] != "BBB" {
		t.Fatalf("unexpected symbols: %+v", got["data.items[].symbol"])
	}
	if _, exists := got["data.missing"]; !exists || got["data.missing"] != nil {
		t.Fatalf("expected missing path as explicit null: %+v", got)
	}
	if out.Coverage["selection"] != "partial" {
		t.Fatalf("expected partial coverage when a selected path is missing: %+v", out.Coverage)
	}

	// Array wildcard missing sub-keys must report partial coverage, never complete.
	arrMiss, err := Dispatch(context.Background(), "json-select", "", Input{
		Bytes:   raw,
		Options: map[string]any{"select": []string{"data.items[].nonexistent"}},
	})
	if err != nil {
		t.Fatalf("array wildcard missing sub-key: %v", err)
	}
	if arrMiss.Coverage["selection"] != "partial" {
		t.Fatalf("array wildcard with missing sub-keys must be partial, got %+v", arrMiss.Coverage)
	}

	// Fail closed on max_bytes exceeded (never emit malformed truncated JSON).
	if _, err := Dispatch(context.Background(), "json-select", "", Input{
		Bytes:    raw,
		MaxBytes: 10,
		Options:  map[string]any{"select": []string{"data.price"}},
	}); err == nil {
		t.Fatal("expected json-select exceeding max_bytes to fail closed")
	}

	// Fail closed on trailing non-JSON garbage, empty dot-segments, whitespace-only selects, non-string selects.
	if _, err := Dispatch(context.Background(), "json-select", "", Input{
		Bytes: []byte(`{"a":1} GARBAGE`),
	}); err == nil {
		t.Fatal("expected trailing data after JSON document to fail closed")
	}
	for _, badPath := range []string{"  ", "data.", "..price", "data..price"} {
		if _, err := Dispatch(context.Background(), "json-select", "", Input{
			Bytes:   raw,
			Options: map[string]any{"select": []string{badPath}},
		}); err == nil {
			t.Errorf("expected invalid select path %q to fail closed", badPath)
		}
	}
	if _, err := Dispatch(context.Background(), "json-select", "", Input{
		Bytes:   raw,
		Options: map[string]any{"select": []any{123}},
	}); err == nil {
		t.Fatal("expected non-string select element to fail closed")
	}
}

func TestSlugValidationAndFailClosedResolve(t *testing.T) {
	for _, bad := range []string{"../pdf", "PDF", "pdf;rm", "a/b", "-bad", "   ", " csv ", "pdf\n"} {
		if err := ValidateSlug(bad); err == nil {
			t.Fatalf("expected slug %q to be rejected", bad)
		}
	}
	t.Setenv("TIDED_READER_NONEXISTENT_XYZ", "none")
	if _, err := ResolveExternal("nonexistent_xyz"); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("expected fail-closed not installed error, got %v", err)
	}
	if _, err := RunExternal(context.Background(), "/bin/sh", "", Input{}); err == nil {
		t.Fatal("expected RunExternal with empty slug to fail")
	}
}

func TestExternalReaderIsolatedSandboxAndCeilings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture test is unix-only")
	}
	t.Setenv("TIDED_HOME", "/should/never/leak")
	t.Setenv("HOME", "/home/should/never/leak")
	dir := t.TempDir()
	script := filepath.Join(dir, "tided-reader-fake")
	body := `#!/bin/sh
set -eu
if [ -n "${TIDED_HOME:-}" ] || [ -n "${HOME:-}" ]; then
  echo '{"schema":"tided.reader/v1","text":"","mime_type":"text/plain","error":"env leaked"}'
  exit 1
fi
exec python3 -c '
import base64, json, sys
req = json.loads(sys.stdin.read())
mode = (req.get("options") or {}).get("mode", "ok")
raw = base64.b64decode(req["content_base64"]).decode("utf-8")
if mode == "oversized":
    print(json.dumps({"schema": "tided.reader/v1", "text": "x" * 100, "mime_type": "text/plain"}))
elif mode == "bad_section":
    print(json.dumps({"schema": "tided.reader/v1", "text": "abc", "mime_type": "text/plain", "sections": [{"id": "s1", "byte_start": 0, "byte_end": 99}]}))
elif mode == "bad_schema":
    print(json.dumps({"schema": "wrong/v0", "text": "abc", "mime_type": "text/plain"}))
elif mode == "malformed":
    print("not-json")
elif mode == "error":
    print(json.dumps({"schema": "tided.reader/v1", "text": "", "mime_type": "text/plain", "error": "encrypted input"}))
    sys.exit(1)
else:
    txt = "EXTRACTED:" + raw.upper()
    print(json.dumps({
      "schema": "tided.reader/v1",
      "text": txt,
      "mime_type": "text/plain",
      "source_as_of": "2026-12-19T12:00:00Z",
      "source_as_of_basis": "reader-meta",
      "sections": [{"id": "p1", "byte_start": 0, "byte_end": len(txt)}],
      "coverage": {"text": "complete"}
    }))
'
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TIDED_READER_FAKE", script)

	// Happy path (including verifying HOME & TIDED_HOME stripped and valid sections).
	out, err := Dispatch(context.Background(), "fake", "", Input{
		Bytes:    []byte("hello pdf"),
		MIMEType: "application/pdf",
	})
	if err != nil {
		t.Fatalf("external reader failed: %v", err)
	}
	if string(out.Text) != "EXTRACTED:HELLO PDF" || out.SourceAsOf != "2026-12-19T12:00:00Z" || out.SourceAsOfBasis != "reader-meta" || len(out.Sections) != 1 {
		t.Fatalf("unexpected external output: %+v text=%q", out, out.Text)
	}

	// Relative binary path resolves cleanly via filepath.Abs despite cmd.Dir = tmpDir.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()
	if _, err := RunExternal(context.Background(), "./tided-reader-fake", "fake", Input{Bytes: []byte("rel")}); err != nil {
		t.Fatalf("relative binPath failed under cmd.Dir=tmpDir: %v", err)
	}

	// Negative boundary checks: oversized text > maxBytes, out-of-bounds section, wrong schema, malformed JSON, structured error.
	if _, err := Dispatch(context.Background(), "fake", "", Input{Bytes: []byte("a"), MaxBytes: 16, Options: map[string]any{"mode": "oversized"}}); err == nil || !strings.Contains(err.Error(), "exceeded max_bytes") {
		t.Fatalf("expected oversized resp.Text error, got %v", err)
	}
	if _, err := Dispatch(context.Background(), "fake", "", Input{Bytes: []byte("a"), Options: map[string]any{"mode": "bad_section"}}); err == nil || !strings.Contains(err.Error(), "out-of-bounds section") {
		t.Fatalf("expected out-of-bounds section error, got %v", err)
	}
	if _, err := Dispatch(context.Background(), "fake", "", Input{Bytes: []byte("a"), Options: map[string]any{"mode": "bad_schema"}}); err == nil || !strings.Contains(err.Error(), "schema") {
		t.Fatalf("expected wrong schema error, got %v", err)
	}
	if _, err := Dispatch(context.Background(), "fake", "", Input{Bytes: []byte("a"), Options: map[string]any{"mode": "malformed"}}); err == nil || !strings.Contains(err.Error(), "malformed JSON") {
		t.Fatalf("expected malformed JSON error, got %v", err)
	}
	if _, err := Dispatch(context.Background(), "fake", "", Input{Bytes: []byte("a"), Options: map[string]any{"mode": "error"}}); err == nil || !strings.Contains(err.Error(), "encrypted input") {
		t.Fatalf("expected structured resp.Error, got %v", err)
	}
}
