// Package reader defines TIDED's file-agnostic content extraction interface:
// raw fetched bytes + MIME type + bounded options -> deterministic canonical text,
// optional source_as_of metadata, byte-span sections, and honest per-dimension coverage.
//
// Core ships zero-dependency stdlib readers ("csv", "json-select"). Heavy or hostile-input
// formats (such as "pdf") attach out-of-process via isolated `tided-reader-<slug>` binaries
// speaking the tided.reader/v1 JSON stdin/stdout contract.
package reader

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// SchemaV1 is the canonical wire schema for external tided-reader-<slug> plugins.
	SchemaV1 = "tided.reader/v1"
	// DefaultMaxBytes bounds extracted output when the caller omits max_bytes.
	DefaultMaxBytes = 1 << 20
	// DefaultMaxRows bounds CSV row output when max_rows is omitted.
	DefaultMaxRows = 10000
	// DefaultTimeout bounds one isolated external reader subprocess execution.
	DefaultTimeout = 60 * time.Second
	// MaxStderrBytes caps captured stderr from an external reader subprocess.
	MaxStderrBytes = 4 << 10
)

var slugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// Input carries raw fetched bytes and bounded extraction options into any Reader.
type Input struct {
	Bytes    []byte
	MIMEType string
	URL      string
	MaxBytes int
	MaxPages int
	MaxRows  int
	Options  map[string]any
}

// Section marks a named half-open byte span [ByteStart, ByteEnd) inside Output.Text.
type Section struct {
	ID        string `json:"id"`
	Title     string `json:"title,omitempty"`
	ByteStart int    `json:"byte_start"`
	ByteEnd   int    `json:"byte_end"`
}

// Output is the canonical deterministic extraction emitted by a Reader.
type Output struct {
	Text            []byte            `json:"-"`
	MIMEType        string            `json:"mime_type"`
	SourceAsOf      string            `json:"source_as_of,omitempty"`
	SourceAsOfBasis string            `json:"source_as_of_basis,omitempty"`
	Truncated       bool              `json:"truncated,omitempty"`
	Sections        []Section         `json:"sections,omitempty"`
	Coverage        map[string]string `json:"coverage,omitempty"`
	Metadata        map[string]any    `json:"metadata,omitempty"`
}

// Reader is TIDED's file-agnostic content extraction interface.
type Reader interface {
	Name() string
	Read(ctx context.Context, in Input) (Output, error)
}

// ValidateSlug checks a reader name. Empty ("") means no reader; non-empty must match
// ^[a-z0-9][a-z0-9_-]{0,31}$ strictly with no leading/trailing whitespace, path separators,
// or shell metacharacters.
func ValidateSlug(name string) error {
	if name == "" {
		return nil
	}
	if !slugRE.MatchString(name) {
		return fmt.Errorf("reader %q: want built-in (csv, json-select) or lowercase slug [a-z0-9_-] (1-32 chars)", name)
	}
	return nil
}

// IsBuiltIn reports whether name is handled by a zero-dependency reader compiled into core.
func IsBuiltIn(name string) bool {
	switch name {
	case "csv", "json-select":
		return true
	default:
		return false
	}
}

// IsExternal reports whether name requires an operator-installed external `tided-reader-<slug>` binary.
func IsExternal(name string) bool {
	return name != "" && !IsBuiltIn(name)
}

// EnvVar returns the operator environment variable used to register an external reader binary.
// Example: "pdf" -> "TIDED_READER_PDF", "office-doc" -> "TIDED_READER_OFFICE_DOC".
func EnvVar(slug string) string {
	norm := strings.ToUpper(strings.ReplaceAll(slug, "-", "_"))
	return "TIDED_READER_" + norm
}

// ResolveExternal locates an operator-installed external reader executable strictly via
// $TIDED_READER_<UPPER_SLUG> or `tided-reader-<slug>` on PATH, failing closed when absent.
func ResolveExternal(slug string) (string, error) {
	if slug == "" {
		return "", errors.New("reader slug is empty")
	}
	if err := ValidateSlug(slug); err != nil {
		return "", err
	}
	if !IsExternal(slug) {
		return "", fmt.Errorf("reader %q is built-in", slug)
	}
	envName := EnvVar(slug)
	if envPath := strings.TrimSpace(os.Getenv(envName)); envPath != "" {
		if strings.EqualFold(envPath, "none") {
			return "", fmt.Errorf("errored: reader %s not installed", slug)
		}
		if p, err := exec.LookPath(envPath); err == nil {
			if abs, err := filepath.Abs(p); err == nil {
				return abs, nil
			}
			return p, nil
		}
		if isExecutableFile(envPath) {
			if abs, err := filepath.Abs(envPath); err == nil {
				return abs, nil
			}
			return envPath, nil
		}
		return "", fmt.Errorf("errored: reader %s not installed (%s is not executable)", slug, envName)
	}
	if p, err := exec.LookPath("tided-reader-" + slug); err == nil {
		if abs, err := filepath.Abs(p); err == nil {
			return abs, nil
		}
		return p, nil
	}
	return "", fmt.Errorf("errored: reader %s not installed", slug)
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode()&0o111 != 0
}

// Dispatch invokes either a built-in stdlib reader or an isolated external reader executable.
func Dispatch(ctx context.Context, name, externalBin string, in Input) (Output, error) {
	if name == "" {
		return Output{}, errors.New("reader name is empty")
	}
	if err := ValidateSlug(name); err != nil {
		return Output{}, err
	}
	switch name {
	case "csv":
		return (CSVReader{}).Read(ctx, in)
	case "json-select":
		return (JSONSelectReader{}).Read(ctx, in)
	default:
		bin := strings.TrimSpace(externalBin)
		if bin == "" {
			var err error
			bin, err = ResolveExternal(name)
			if err != nil {
				return Output{}, err
			}
		}
		return RunExternal(ctx, bin, name, in)
	}
}

// CSVReader extracts deterministic, bounded CSV slices with optional column projection and row sorting.
type CSVReader struct{}

func (CSVReader) Name() string { return "csv" }

func (CSVReader) Read(_ context.Context, in Input) (Output, error) {
	maxBytes := in.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	maxRows := in.MaxRows
	if maxRows <= 0 {
		if v, ok := optInt(in.Options, "max_rows"); ok && v > 0 {
			maxRows = v
		} else {
			maxRows = DefaultMaxRows
		}
	}

	rawBytes := bytes.TrimPrefix(in.Bytes, []byte{0xEF, 0xBB, 0xBF}) // strip optional UTF-8 BOM
	r := csv.NewReader(bytes.NewReader(rawBytes))
	r.FieldsPerRecord = -1 // tolerate ragged rows cleanly
	if rawDelim, exists := optRaw(in.Options, "delimiter"); exists {
		delim, ok := rawDelim.(string)
		if !ok || len(delim) != 1 || delim[0] == '"' || delim[0] == '\r' || delim[0] == '\n' {
			return Output{}, fmt.Errorf("csv reader: delimiter %v must be a single character (not quote or newline)", rawDelim)
		}
		r.Comma = rune(delim[0])
	}
	records, err := r.ReadAll()
	if err != nil {
		return Output{}, fmt.Errorf("csv reader: %w", err)
	}
	if len(records) == 0 {
		return Output{
			Text:            nil,
			MIMEType:        "text/csv",
			SourceAsOfBasis: "none",
			Coverage:        map[string]string{"rows": "empty"},
		}, nil
	}

	header := records[0]
	rows := records[1:]
	colsOpt, err := optStringSlice(in.Options, "columns")
	if err != nil {
		return Output{}, fmt.Errorf("csv reader: %w", err)
	}

	// Determine selected column indices (first-match preserved for duplicate header names).
	var colIdx []int
	if len(colsOpt) == 0 {
		colIdx = make([]int, len(header))
		for i := range header {
			colIdx[i] = i
		}
	} else {
		headerMap := map[string]int{}
		for i, h := range header {
			k := strings.TrimSpace(h)
			if _, exists := headerMap[k]; !exists {
				headerMap[k] = i
			}
		}
		for _, want := range colsOpt {
			w := strings.TrimSpace(want)
			if idx, ok := headerMap[w]; ok {
				colIdx = append(colIdx, idx)
			} else if n, err := strconv.Atoi(w); err == nil && n >= 0 && n < len(header) {
				colIdx = append(colIdx, n)
			} else {
				return Output{}, fmt.Errorf("csv reader: unknown column %q", want)
			}
		}
	}

	// Optional deterministic row sort by column name (first-match from original header).
	if sortBy := strings.TrimSpace(optString(in.Options, "sort_by")); sortBy != "" {
		sortCol := -1
		for i, h := range header {
			if strings.TrimSpace(h) == sortBy {
				sortCol = i
				break
			}
		}
		if sortCol < 0 {
			return Output{}, fmt.Errorf("csv reader: unknown sort_by column %q", sortBy)
		}
		sort.SliceStable(rows, func(i, j int) bool {
			vi, vj := cellAt(rows[i], sortCol), cellAt(rows[j], sortCol)
			return vi < vj
		})
	}

	var buf bytes.Buffer
	cw := csv.NewWriter(&buf)
	projHeader := projectRow(header, colIdx)
	if err := cw.Write(projHeader); err != nil {
		return Output{}, err
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		return Output{}, err
	}
	headerEnd := buf.Len()
	if headerEnd > maxBytes {
		return Output{}, fmt.Errorf("csv reader: projected header (%d bytes) exceeds max_bytes (%d)", headerEnd, maxBytes)
	}

	truncated := false
	rowsWritten := 0
	for i, row := range rows {
		if i >= maxRows {
			truncated = true
			break
		}
		var lineBuf bytes.Buffer
		lw := csv.NewWriter(&lineBuf)
		if err := lw.Write(projectRow(row, colIdx)); err != nil {
			return Output{}, err
		}
		lw.Flush()
		if err := lw.Error(); err != nil {
			return Output{}, err
		}
		if buf.Len()+lineBuf.Len() > maxBytes {
			truncated = true
			break
		}
		buf.Write(lineBuf.Bytes())
		rowsWritten++
	}

	cov := "complete"
	if truncated {
		cov = "partial"
	}
	sections := []Section{
		{ID: "header", Title: "Header", ByteStart: 0, ByteEnd: headerEnd},
	}
	if buf.Len() > headerEnd {
		sections = append(sections, Section{ID: "rows", Title: "Rows", ByteStart: headerEnd, ByteEnd: buf.Len()})
	}
	return Output{
		Text:            buf.Bytes(),
		MIMEType:        "text/csv",
		SourceAsOfBasis: "none",
		Truncated:       truncated,
		Sections:        sections,
		Coverage:        map[string]string{"rows": cov, "columns": "complete"},
		Metadata: map[string]any{
			"rows_total":   len(rows),
			"rows_written": rowsWritten,
			"columns":      projHeader,
		},
	}, nil
}

func cellAt(row []string, idx int) string {
	if idx < 0 || idx >= len(row) {
		return ""
	}
	return row[idx]
}

func projectRow(row []string, idxs []int) []string {
	out := make([]string, len(idxs))
	for i, idx := range idxs {
		out[i] = cellAt(row, idx)
	}
	return out
}

// JSONSelectReader projects specified dotted paths (supporting [] array traversal) from a single
// JSON document into deterministic, sorted-key JSON output bounded by max_bytes (fail-closed if
// encoded output exceeds max_bytes rather than emitting malformed truncated JSON).
type JSONSelectReader struct{}

func (JSONSelectReader) Name() string { return "json-select" }

func (JSONSelectReader) Read(_ context.Context, in Input) (Output, error) {
	maxBytes := in.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	var doc any
	dec := json.NewDecoder(bytes.NewReader(in.Bytes))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return Output{}, fmt.Errorf("json-select reader: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return Output{}, errors.New("json-select reader: unexpected trailing data after JSON document")
	}

	rawSelects, err := optStringSlice(in.Options, "select")
	if err != nil {
		return Output{}, fmt.Errorf("json-select reader: %w", err)
	}
	var selects []string
	for _, path := range rawSelects {
		p := strings.TrimSpace(path)
		if p == "" {
			return Output{}, errors.New("json-select reader: empty path in select option")
		}
		parts := strings.Split(p, ".")
		for _, seg := range parts {
			if seg == "" {
				return Output{}, fmt.Errorf("json-select reader: invalid empty segment in path %q", p)
			}
		}
		selects = append(selects, p)
	}

	var projected any
	missingPaths := 0
	if len(selects) == 0 {
		projected = doc
	} else {
		result := make(map[string]any, len(selects))
		for _, p := range selects {
			val, found, partial := extractJSONPath(doc, strings.Split(p, "."))
			if !found {
				result[p] = nil
				missingPaths++
			} else {
				result[p] = val
				if partial {
					missingPaths++
				}
			}
		}
		projected = result
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(projected); err != nil {
		return Output{}, fmt.Errorf("json-select reader: encode: %w", err)
	}
	outBytes := buf.Bytes()
	if len(outBytes) > maxBytes {
		return Output{}, fmt.Errorf("json-select reader: projected JSON (%d bytes) exceeds max_bytes (%d)", len(outBytes), maxBytes)
	}

	cov := "complete"
	if missingPaths > 0 {
		cov = "partial"
	}
	return Output{
		Text:            outBytes,
		MIMEType:        "application/json",
		SourceAsOfBasis: "none",
		Truncated:       false,
		Sections:        []Section{{ID: "root", Title: "Projected JSON", ByteStart: 0, ByteEnd: len(outBytes)}},
		Coverage:        map[string]string{"selection": cov},
		Metadata: map[string]any{
			"selected_paths": len(selects),
			"missing_paths":  missingPaths,
		},
	}, nil
}

// extractJSONPath walks dotted keys and "field[]" array wildcard segments deterministically.
// Returns (value, found, partial) where partial is true when an array wildcard matched the array
// itself but one or more elements missed a nested sub-path.
func extractJSONPath(node any, parts []string) (any, bool, bool) {
	if len(parts) == 0 {
		return node, true, false
	}
	seg := parts[0]
	rest := parts[1:]
	isArray := strings.HasSuffix(seg, "[]")
	key := strings.TrimSuffix(seg, "[]")

	cur := node
	if key != "" {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false, false
		}
		v, exists := m[key]
		if !exists {
			return nil, false, false
		}
		cur = v
	} else if !isArray {
		return nil, false, false
	}
	if isArray {
		arr, ok := cur.([]any)
		if !ok {
			return nil, false, false
		}
		out := make([]any, 0, len(arr))
		anyMissing := false
		for _, elem := range arr {
			if len(rest) == 0 {
				out = append(out, elem)
			} else if sub, ok, subPartial := extractJSONPath(elem, rest); ok {
				out = append(out, sub)
				if subPartial {
					anyMissing = true
				}
			} else {
				out = append(out, nil)
				anyMissing = true
			}
		}
		return out, true, anyMissing
	}
	return extractJSONPath(cur, rest)
}

type wireRequest struct {
	Schema        string         `json:"schema"`
	Reader        string         `json:"reader"`
	URL           string         `json:"url,omitempty"`
	MIMEType      string         `json:"mime_type,omitempty"`
	ContentBase64 string         `json:"content_base64"`
	MaxBytes      int            `json:"max_bytes,omitempty"`
	MaxPages      int            `json:"max_pages,omitempty"`
	MaxRows       int            `json:"max_rows,omitempty"`
	Options       map[string]any `json:"options,omitempty"`
}

type wireResponse struct {
	Schema          string            `json:"schema"`
	Text            string            `json:"text"`
	MIMEType        string            `json:"mime_type"`
	SourceAsOf      string            `json:"source_as_of,omitempty"`
	SourceAsOfBasis string            `json:"source_as_of_basis,omitempty"`
	Truncated       bool              `json:"truncated,omitempty"`
	Sections        []Section         `json:"sections,omitempty"`
	Coverage        map[string]string `json:"coverage,omitempty"`
	Metadata        map[string]any    `json:"metadata,omitempty"`
	Error           string            `json:"error,omitempty"`
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if rem := l.max - l.buf.Len(); rem > 0 {
		if len(p) > rem {
			l.buf.Write(p[:rem])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string { return l.buf.String() }

func sanitizedEnv(tmpDir string) []string {
	allow := []string{"PATH", "SYSTEMROOT", "WINDIR"}
	env := make([]string, 0, len(allow)+3)
	env = append(env, "TMPDIR="+tmpDir, "TEMP="+tmpDir, "TMP="+tmpDir)
	for _, k := range allow {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// RunExternal executes an operator-installed `tided-reader-<slug>` binary inside a stripped-env,
// temporary-workdir, bounded-pipe child process speaking tided.reader/v1 JSON stdin/stdout.
func RunExternal(ctx context.Context, binPath, slug string, in Input) (Output, error) {
	if slug == "" {
		return Output{}, errors.New("reader slug is empty")
	}
	if err := ValidateSlug(slug); err != nil {
		return Output{}, err
	}
	binPath = strings.TrimSpace(binPath)
	if binPath == "" {
		return Output{}, fmt.Errorf("errored: reader %s not installed", slug)
	}
	absBin, err := filepath.Abs(binPath)
	if err != nil {
		return Output{}, fmt.Errorf("resolve reader %s binary %q: %w", slug, binPath, err)
	}
	if !isExecutableFile(absBin) {
		return Output{}, fmt.Errorf("errored: reader %s binary %q is not executable", slug, binPath)
	}

	tmpDir, err := os.MkdirTemp("", "tided-reader-*")
	if err != nil {
		return Output{}, fmt.Errorf("reader temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	maxBytes := in.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	reqBytes, err := json.Marshal(wireRequest{
		Schema:        SchemaV1,
		Reader:        slug,
		URL:           in.URL,
		MIMEType:      in.MIMEType,
		ContentBase64: base64.StdEncoding.EncodeToString(in.Bytes),
		MaxBytes:      maxBytes,
		MaxPages:      in.MaxPages,
		MaxRows:       in.MaxRows,
		Options:       in.Options,
	})
	if err != nil {
		return Output{}, fmt.Errorf("encode reader request: %w", err)
	}

	rctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()

	cmd := exec.CommandContext(rctx, absBin)
	cmd.Dir = tmpDir
	cmd.Env = sanitizedEnv(tmpDir)
	cmd.Stdin = bytes.NewReader(reqBytes)
	cmd.WaitDelay = 5 * time.Second

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return Output{}, fmt.Errorf("reader stdout pipe: %w", err)
	}
	stderr := &limitedBuffer{max: MaxStderrBytes}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return Output{}, fmt.Errorf("start reader %s: %w", slug, err)
	}

	readCap := int64(maxBytes)*2 + (2 << 20)
	outBytes, readErr := io.ReadAll(io.LimitReader(stdoutPipe, readCap+1))
	exceeded := int64(len(outBytes)) > readCap
	if exceeded {
		cancel()
		_ = stdoutPipe.Close()
	}
	waitErr := cmd.Wait()

	if exceeded {
		return Output{}, fmt.Errorf("reader %s exceeded output ceiling", slug)
	}
	if readErr != nil {
		return Output{}, fmt.Errorf("read output from reader %s: %w", slug, readErr)
	}

	// Unmarshal once: external readers emit structured JSON error payloads even on non-zero exit.
	var resp wireResponse
	jsonErr := json.Unmarshal(outBytes, &resp)
	if jsonErr == nil && resp.Error != "" {
		return Output{}, fmt.Errorf("reader %s: %s", slug, resp.Error)
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 240 {
			msg = msg[:240]
		}
		if msg != "" {
			return Output{}, fmt.Errorf("reader %s failed (%v): %s", slug, waitErr, msg)
		}
		return Output{}, fmt.Errorf("reader %s failed: %w", slug, waitErr)
	}
	if jsonErr != nil {
		return Output{}, fmt.Errorf("reader %s returned malformed JSON: %w", slug, jsonErr)
	}
	if resp.Schema != SchemaV1 {
		return Output{}, fmt.Errorf("reader %s returned schema %q, want %q", slug, resp.Schema, SchemaV1)
	}
	if len(resp.Text) > maxBytes {
		return Output{}, fmt.Errorf("reader %s text (%d bytes) exceeded max_bytes (%d)", slug, len(resp.Text), maxBytes)
	}
	for i, sec := range resp.Sections {
		if sec.ByteStart < 0 || sec.ByteEnd < sec.ByteStart || sec.ByteEnd > len(resp.Text) {
			return Output{}, fmt.Errorf("reader %s returned out-of-bounds section[%d] [%d,%d) for %d-byte text", slug, i, sec.ByteStart, sec.ByteEnd, len(resp.Text))
		}
	}
	mime := strings.TrimSpace(resp.MIMEType)
	if mime == "" {
		mime = "text/plain"
	}
	return Output{
		Text:            []byte(resp.Text),
		MIMEType:        mime,
		SourceAsOf:      resp.SourceAsOf,
		SourceAsOfBasis: resp.SourceAsOfBasis,
		Truncated:       resp.Truncated,
		Sections:        resp.Sections,
		Coverage:        resp.Coverage,
		Metadata:        resp.Metadata,
	}, nil
}

func optRaw(opts map[string]any, key string) (any, bool) {
	if opts == nil {
		return nil, false
	}
	v, ok := opts[key]
	return v, ok
}

func optString(opts map[string]any, key string) string {
	if opts == nil {
		return ""
	}
	s, _ := opts[key].(string)
	return s
}

func optInt(opts map[string]any, key string) (int, bool) {
	if opts == nil {
		return 0, false
	}
	switch v := opts[key].(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n), true
		}
	}
	return 0, false
}

func optStringSlice(opts map[string]any, key string) ([]string, error) {
	if opts == nil {
		return nil, nil
	}
	raw, ok := opts[key]
	if !ok {
		return nil, nil
	}
	switch v := raw.(type) {
	case []string:
		return v, nil
	case []any:
		out := make([]string, 0, len(v))
		for i, elem := range v {
			s, ok := elem.(string)
			if !ok {
				return nil, fmt.Errorf("option %q[%d] must be a string, got %T", key, i, elem)
			}
			out = append(out, s)
		}
		return out, nil
	case string:
		if strings.TrimSpace(v) == "" {
			return nil, fmt.Errorf("option %q must not be empty", key)
		}
		return strings.Split(v, ","), nil
	default:
		return nil, fmt.Errorf("option %q must be a string list, got %T", key, raw)
	}
}
