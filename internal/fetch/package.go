package fetch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"

	"github.com/tided-io/tided/internal/pagecomp"
	"github.com/tided-io/tided/internal/store"
)

const (
	// CapturePackageSchema identifies the canonical index manifest of capture="package".
	CapturePackageSchema = "tided.capture-package/v1"
	// CaptureScreenshotSchema identifies the canonical index manifest of capture="screenshot".
	CaptureScreenshotSchema = "tided.capture-screenshot/v1"
)

// ArtifactEntry describes one sibling file inside a multi-file capture bundle.
type ArtifactEntry struct {
	Path     string `json:"path"`
	MIMEType string `json:"mime_type"`
	Bytes    int    `json:"bytes"`
	SHA256   string `json:"sha256"`
}

// PackageFeatures carries flat typed numeric and categorical measurements extracted from
// the captured package so downstream policy or formulaic rule engines can consume them cleanly.
type PackageFeatures struct {
	HTTPStatus               int    `json:"http_status"`
	RawBytes                 int    `json:"raw_bytes"`
	RedirectHops             int    `json:"redirect_hops"`
	MetaRefreshCount         int    `json:"meta_refresh_count"`
	JSRedirectIndicatorCount int    `json:"js_redirect_indicator_count"`
	ComponentsEmitted        int    `json:"components_emitted"`
	TablesCount              int    `json:"tables_count"`
	MediaCount               int    `json:"media_count"`
	ControlsCount            int    `json:"controls_count"`
	FramesCount              int    `json:"frames_count"`
	ScriptsCount             int    `json:"scripts_count"`
	CoverageStatus           string `json:"coverage_status"`
	ScreenshotCaptured       bool   `json:"screenshot_captured"`
}

// CapturePackageManifest is the deterministic JSON document stored at path "index" for capture="package".
type CapturePackageManifest struct {
	Schema         string          `json:"schema"`
	Capture        string          `json:"capture"`
	FinalURL       string          `json:"final_url"`
	Representation string          `json:"representation"`
	ContentType    string          `json:"content_type"`
	HTTPStatus     int             `json:"http_status"`
	RenderWaitMS   int             `json:"render_wait_ms,omitempty"`
	Driver         string          `json:"driver"`
	Tools          []string        `json:"tools"`
	Artifacts      []ArtifactEntry `json:"artifacts"`
	Features       PackageFeatures `json:"features"`
}

// CaptureScreenshotManifest is the deterministic JSON document stored at path "index" for capture="screenshot".
type CaptureScreenshotManifest struct {
	Schema       string        `json:"schema"`
	Capture      string        `json:"capture"`
	FinalURL     string        `json:"final_url"`
	Viewport     string        `json:"viewport"`
	RenderWaitMS int           `json:"render_wait_ms,omitempty"`
	Driver       string        `json:"driver"`
	Screenshot   ArtifactEntry `json:"screenshot"`
}

// PackageBuildInput supplies all captured artifacts to assemble an atomic multi-file package.
type PackageBuildInput struct {
	RawBody      []byte // stored as it came
	Text         []byte // the page in UTF-8, which the parts are read from; RawBody when nil
	Charset      string // the encoding Text was read in, "" when it is RawBody
	ContentType  string
	FinalURL     string
	HTTPStatus   int
	Rendered     bool
	RenderWaitMS int
	Driver       string
	Parsers      []string
	Tools        []string
	Trace        *RedirectTrace
	Screenshot   []byte
}

func canonicalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func effectiveDriverName(driver string, rendered bool) string {
	if s := strings.TrimSpace(driver); s != "" {
		return s
	}
	if rendered {
		return "chrome"
	}
	return "http"
}

// BuildCapturePackage builds the atomic multi-file version bundle for capture="package".
// Files emitted: index (package manifest JSON), raw.html (or raw.bin/raw.txt), components.json,
// optional links.txt (for HTML), optional redirects.json, and optional screenshot.png.
func BuildCapturePackage(ctx context.Context, in PackageBuildInput) ([]WorkerFile, error) {
	rep := pagecomp.RepHTTPHTML
	if in.Rendered {
		rep = pagecomp.RepRenderedDOM
	}
	rawPath := "raw.html"
	rawMIME := strings.TrimSpace(in.ContentType)
	if rawMIME == "" {
		rawMIME = "application/octet-stream"
	}
	if !strings.Contains(strings.ToLower(rawMIME), "html") {
		rawPath = "raw.body"
	}

	opts := pagecomp.DefaultOptions()
	if len(in.Parsers) > 0 {
		sel, err := pagecomp.ParseModuleSelection(in.Parsers)
		if err != nil {
			return nil, err
		}
		opts.Modules = &sel
		opts.StaticScriptSyntax = sel.ScriptSyntax
	}

	text := in.Text
	if text == nil {
		text = in.RawBody
	}
	doc, err := pagecomp.Extract(ctx, pagecomp.Input{
		Body:           text,
		DocumentURL:    in.FinalURL,
		ContentType:    in.ContentType,
		Charset:        in.Charset,
		Representation: rep,
	}, opts)
	if err != nil {
		return nil, err
	}
	compJSON, err := doc.MarshalCanonical()
	if err != nil {
		return nil, err
	}

	siblings := []WorkerFile{
		{Path: rawPath, Content: in.RawBody, MIMEType: rawMIME},
		{Path: "components.json", Content: compJSON, MIMEType: "application/json"},
	}

	if strings.Contains(strings.ToLower(rawMIME), "html") {
		if links := Links(text, in.Charset, in.FinalURL); len(links) > 0 {
			siblings = append(siblings, WorkerFile{Path: "links.txt", Content: links, MIMEType: "text/plain"})
		}
	}

	redirectHops := 0
	metaRefreshCount := 0
	jsRedirectCount := 0
	if in.Trace != nil {
		traceJSON, err := in.Trace.MarshalCanonical()
		if err != nil {
			return nil, err
		}
		siblings = append(siblings, WorkerFile{Path: "redirects.json", Content: traceJSON, MIMEType: "application/json"})
		redirectHops = in.Trace.HopCount
		metaRefreshCount = len(in.Trace.MetaRefreshTargets)
		jsRedirectCount = len(in.Trace.JSRedirectIndicators)
	}

	if len(in.Screenshot) > 0 {
		siblings = append(siblings, WorkerFile{Path: "screenshot.png", Content: in.Screenshot, MIMEType: "image/png"})
	}

	sort.Slice(siblings, func(i, j int) bool { return siblings[i].Path < siblings[j].Path })

	entries := make([]ArtifactEntry, 0, len(siblings))
	for _, f := range siblings {
		entries = append(entries, ArtifactEntry{
			Path:     f.Path,
			MIMEType: f.MIMEType,
			Bytes:    len(f.Content),
			SHA256:   sha256HexBytes(f.Content),
		})
	}

	tools := in.Tools
	if tools == nil {
		tools = []string{}
	}
	manifest := CapturePackageManifest{
		Schema:         CapturePackageSchema,
		Capture:        CapturePackage,
		FinalURL:       in.FinalURL,
		Representation: rep,
		ContentType:    rawMIME,
		HTTPStatus:     in.HTTPStatus,
		RenderWaitMS:   in.RenderWaitMS,
		Driver:         effectiveDriverName(in.Driver, in.Rendered),
		Tools:          tools,
		Artifacts:      entries,
		Features: PackageFeatures{
			HTTPStatus:               in.HTTPStatus,
			RawBytes:                 len(in.RawBody),
			RedirectHops:             redirectHops,
			MetaRefreshCount:         metaRefreshCount,
			JSRedirectIndicatorCount: jsRedirectCount,
			ComponentsEmitted:        doc.Coverage.Stats.ComponentsEmitted,
			TablesCount:              len(doc.Tables),
			MediaCount:               len(doc.Media),
			ControlsCount:            len(doc.Controls),
			FramesCount:              len(doc.Frames),
			ScriptsCount:             len(doc.Scripts),
			CoverageStatus:           doc.Coverage.Status,
			ScreenshotCaptured:       len(in.Screenshot) > 0,
		},
	}
	indexJSON, err := canonicalJSON(manifest)
	if err != nil {
		return nil, err
	}

	out := make([]WorkerFile, 0, len(siblings)+1)
	out = append(out, WorkerFile{Path: store.Path, Content: indexJSON, MIMEType: "application/json"})
	out = append(out, siblings...)
	return out, nil
}

// BuildCaptureScreenshot builds the atomic version bundle for capture="screenshot".
func BuildCaptureScreenshot(pngBytes []byte, finalURL, viewport string, waitMS int, driver string) ([]WorkerFile, error) {
	if strings.TrimSpace(viewport) == "" {
		viewport = DefaultScreenshotViewport
	}
	entry := ArtifactEntry{
		Path:     "screenshot.png",
		MIMEType: "image/png",
		Bytes:    len(pngBytes),
		SHA256:   sha256HexBytes(pngBytes),
	}
	manifest := CaptureScreenshotManifest{
		Schema:       CaptureScreenshotSchema,
		Capture:      CaptureScreenshot,
		FinalURL:     finalURL,
		Viewport:     viewport,
		RenderWaitMS: waitMS,
		Driver:       effectiveDriverName(driver, true),
		Screenshot:   entry,
	}
	indexJSON, err := canonicalJSON(manifest)
	if err != nil {
		return nil, err
	}
	return []WorkerFile{
		{Path: store.Path, Content: indexJSON, MIMEType: "application/json"},
		{Path: "screenshot.png", Content: pngBytes, MIMEType: "image/png"},
	}, nil
}
