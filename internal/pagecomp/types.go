// Package pagecomp implements a clean-room, bounded HTML5 structural page-component extractor
// emitting deterministic tided.page-components/v1 JSON documents (docs/design/page-components.md).
package pagecomp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

const (
	// SchemaVersion identifies the canonical JSON output schema.
	SchemaVersion = "tided.page-components/v1"
	// ExtractorName identifies this parser implementation.
	ExtractorName = "tided-pagecomp"
	// ExtractorVersion identifies the structural extraction contract version.
	ExtractorVersion = "1.0.0"
	// ParserName records the underlying HTML5 parser library.
	ParserName = "golang.org/x/net/html"
)

// Input representations identify which retained byte stream spans refer to.
const (
	RepHTTPHTML    = "http_html"
	RepRenderedDOM = "rendered_dom"
	RepRawHTML     = "raw_html"
)

// Coverage status values.
const (
	CoverageComplete     = "complete"
	CoveragePartial      = "partial"
	CoverageUnsupported  = "unsupported"
	CoverageUnavailable  = "unavailable"
	CoverageNotRequested = "not_requested"
)

// Span precision levels describe how a source byte range was aligned to the input bytes.
const (
	PrecisionExactToken             = "exact_token"
	PrecisionMultiplePossibleTokens = "multiple_possible_tokens"
	PrecisionEnclosingFallback      = "enclosing_fallback"
	PrecisionNone                   = "none"
)

// Input carries exact retained document bytes and their capture-layer context.
type Input struct {
	Body           []byte // in UTF-8
	DocumentURL    string
	ContentType    string
	Charset        string // the encoding Body was converted from, "" when it is as it was retained
	Representation string
}

// Budgets bounds every dimension of structural extraction so hostile or oversized inputs
// fail closed with explicit partial coverage rather than exhausting memory or CPU.
type Budgets struct {
	Profile          string `json:"profile"`
	MaxInputBytes    int    `json:"max_input_bytes"`
	MaxTokens        int    `json:"max_tokens"`
	MaxNodes         int    `json:"max_nodes"`
	MaxDepth         int    `json:"max_depth"`
	MaxComponents    int    `json:"max_components"`
	MaxTextBytes     int    `json:"max_text_bytes"`
	MaxRelationships int    `json:"max_relationships"`
	MaxTableCells    int    `json:"max_table_cells"`
	MaxScriptBytes   int    `json:"max_script_bytes"`
}

// ModuleSelection selects which structural projections run over the retained document bytes.
// Any disabled module reports coverage "not_requested" instead of an empty complete result.
type ModuleSelection struct {
	Text         bool `json:"text"`
	Links        bool `json:"links"`
	Controls     bool `json:"controls"`
	Frames       bool `json:"frames"`
	Scripts      bool `json:"scripts"`
	ScriptSyntax bool `json:"script_syntax"`
	Tables       bool `json:"tables"`
	Media        bool `json:"media"`
}

// AllModules enables every structural projection.
func AllModules() ModuleSelection {
	return ModuleSelection{
		Text:         true,
		Links:        true,
		Controls:     true,
		Frames:       true,
		Scripts:      true,
		ScriptSyntax: true,
		Tables:       true,
		Media:        true,
	}
}

// ParseModuleSelection parses a comma-separated or slice list of parser module names.
// Allowed names: "all", "text", "links", "controls", "frames", "scripts", "script_syntax", "tables", "media".
func ParseModuleSelection(names []string) (ModuleSelection, error) {
	if len(names) == 0 {
		return AllModules(), nil
	}
	var sel ModuleSelection
	for _, raw := range names {
		for _, part := range splitComma(raw) {
			switch part {
			case "":
				continue
			case "all":
				sel = AllModules()
			case "text":
				sel.Text = true
			case "links":
				sel.Links = true
			case "controls":
				sel.Controls = true
			case "frames":
				sel.Frames = true
			case "scripts":
				sel.Scripts = true
			case "script_syntax":
				sel.Scripts = true
				sel.ScriptSyntax = true
			case "tables":
				sel.Tables = true
			case "media":
				sel.Media = true
			default:
				return ModuleSelection{}, fmt.Errorf("unknown parser module %q (want all, text, links, controls, frames, scripts, script_syntax, tables, media)", part)
			}
		}
	}
	return sel, nil
}

func splitComma(s string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == ',' {
			part := bytes.TrimSpace([]byte(s[start:i]))
			if len(part) > 0 {
				out = append(out, string(bytes.ToLower(part)))
			}
			start = i + 1
		}
	}
	return out
}

// Options configures optional extractor modules and resource budgets.
type Options struct {
	Modules            *ModuleSelection `json:"modules,omitempty"`
	StaticScriptSyntax bool             `json:"static_script_syntax"`
	Budgets            Budgets          `json:"budgets"`
}

// DefaultBudgets returns conservative ceilings suitable for local daemon and batch extraction.
func DefaultBudgets() Budgets {
	return Budgets{
		Profile:          "default",
		MaxInputBytes:    8 << 20, // 8 MiB
		MaxTokens:        250000,
		MaxNodes:         100000,
		MaxDepth:         128,
		MaxComponents:    4096,
		MaxTextBytes:     512 << 10, // 512 KiB emitted text runs
		MaxRelationships: 8192,
		MaxTableCells:    4096,
		MaxScriptBytes:   256 << 10, // 256 KiB per inline script lexical scan
	}
}

// DefaultOptions returns the standard extraction options (all modules enabled).
func DefaultOptions() Options {
	all := AllModules()
	return Options{
		Modules:            &all,
		StaticScriptSyntax: true,
		Budgets:            DefaultBudgets(),
	}
}

func (o Options) effectiveModules() ModuleSelection {
	if o.Modules == nil {
		m := AllModules()
		m.ScriptSyntax = o.StaticScriptSyntax
		return m
	}
	m := *o.Modules
	if !m.Scripts {
		m.ScriptSyntax = false
	}
	return m
}

func (o Options) normalized() Options {
	def := DefaultBudgets()
	m := o.effectiveModules()
	o.Modules = &m
	o.StaticScriptSyntax = m.ScriptSyntax
	if o.Budgets.Profile == "" {
		o.Budgets.Profile = def.Profile
	}
	if o.Budgets.MaxInputBytes <= 0 {
		o.Budgets.MaxInputBytes = def.MaxInputBytes
	}
	if o.Budgets.MaxTokens <= 0 {
		o.Budgets.MaxTokens = def.MaxTokens
	}
	if o.Budgets.MaxNodes <= 0 {
		o.Budgets.MaxNodes = def.MaxNodes
	}
	if o.Budgets.MaxDepth <= 0 {
		o.Budgets.MaxDepth = def.MaxDepth
	}
	if o.Budgets.MaxComponents <= 0 {
		o.Budgets.MaxComponents = def.MaxComponents
	}
	if o.Budgets.MaxTextBytes <= 0 {
		o.Budgets.MaxTextBytes = def.MaxTextBytes
	}
	if o.Budgets.MaxRelationships <= 0 {
		o.Budgets.MaxRelationships = def.MaxRelationships
	}
	if o.Budgets.MaxTableCells <= 0 {
		o.Budgets.MaxTableCells = def.MaxTableCells
	}
	if o.Budgets.MaxScriptBytes <= 0 {
		o.Budgets.MaxScriptBytes = def.MaxScriptBytes
	}
	return o
}

func (o Options) digest() string {
	b, _ := json.Marshal(o.normalized())
	return sha256Hex(b)
}

// Document is the top-level deterministic tided.page-components/v1 payload.
// Wall-clock timestamps are intentionally omitted so identical inputs produce identical SHA-256 digests.
type Document struct {
	Schema        string         `json:"schema"`
	Extractor     ExtractorInfo  `json:"extractor"`
	Input         InputInfo      `json:"input"`
	Coverage      Coverage       `json:"coverage"`
	Components    []Component    `json:"components"`
	Relationships []Relationship `json:"relationships"`
	Controls      []Control      `json:"controls"`
	Frames        []Frame        `json:"frames"`
	Scripts       []Script       `json:"scripts"`
	Tables        []Table        `json:"tables"`
	Media         []Media        `json:"media"`
}

// ExtractorInfo records parser/schema identity and effective options.
type ExtractorInfo struct {
	Name               string          `json:"name"`
	Version            string          `json:"version"`
	Parser             string          `json:"parser"`
	Modules            ModuleSelection `json:"modules"`
	StaticScriptSyntax bool            `json:"static_script_syntax"`
	Budgets            Budgets         `json:"budgets"`
}

// InputInfo binds every extracted span and feature to the exact retained byte slice. When Charset
// is set, that slice is the page converted from it to UTF-8, and no longer the page as it came.
type InputInfo struct {
	DocumentURL      string `json:"document_url,omitempty"`
	EffectiveBaseURL string `json:"effective_base_url,omitempty"`
	Representation   string `json:"representation"`
	ContentType      string `json:"content_type,omitempty"`
	Charset          string `json:"charset,omitempty"`
	Bytes            int    `json:"bytes"`
	SHA256           string `json:"sha256"`
}

// Coverage reports completion state and any exhausted limits per extraction dimension.
type Coverage struct {
	Status        string   `json:"status"`
	HTMLTree      string   `json:"html_tree"`
	TextRuns      string   `json:"text_runs"`
	Controls      string   `json:"controls"`
	Links         string   `json:"links"`
	Media         string   `json:"media"`
	Scripts       string   `json:"scripts"`
	ScriptSyntax  string   `json:"script_syntax"`
	Frames        string   `json:"frames"`
	LimitsReached []string `json:"limits_reached"`
	Reasons       []string `json:"reasons"`
	Stats         Stats    `json:"stats"`
}

// Stats summarizes bounded parse counters for benchmarking and triage.
type Stats struct {
	TokensScanned     int `json:"tokens_scanned"`
	NodesVisited      int `json:"nodes_visited"`
	ComponentsEmitted int `json:"components_emitted"`
	InferredNodes     int `json:"inferred_nodes"`
	ParseRepairs      int `json:"parse_repairs"`
	MaxDepthSeen      int `json:"max_depth_seen"`
}

// Span is a half-open byte range [ByteStart, ByteEnd) into the exact retained input bytes.
type Span struct {
	ByteStart      int    `json:"byte_start"`
	ByteEnd        int    `json:"byte_end"`
	SHA256         string `json:"sha256"`
	Precision      string `json:"precision"`
	CandidateCount int    `json:"candidate_count,omitempty"`
}

// TextRun is one contiguous decoded text segment bound to its source span.
type TextRun struct {
	Text string `json:"text"`
	Span *Span  `json:"span,omitempty"`
}

// Component represents one structural HTML node in document order.
type Component struct {
	ID             string            `json:"id"`
	ParentID       string            `json:"parent_id,omitempty"`
	Order          int               `json:"order"`
	Kind           string            `json:"kind"`
	Tag            string            `json:"tag"`
	Inert          bool              `json:"inert"`
	HiddenDeclared bool              `json:"hidden_declared"`
	Inferred       bool              `json:"inferred"`
	RepairReason   string            `json:"repair_reason,omitempty"`
	Attrs          map[string]string `json:"attrs,omitempty"`
	Text           string            `json:"text,omitempty"`
	TextRuns       []TextRun         `json:"text_runs,omitempty"`
	Span           *Span             `json:"span,omitempty"`
}

// Relationship captures explicit structural or declared resource associations.
type Relationship struct {
	Kind      string `json:"kind"`
	FromID    string `json:"from_id"`
	ToID      string `json:"to_id,omitempty"`
	Attr      string `json:"attr,omitempty"`
	RawRef    string `json:"raw_ref,omitempty"`
	TargetURL string `json:"target_url,omitempty"`
	Basis     string `json:"basis"`
	Ambiguous bool   `json:"ambiguous"`
}

// Control indexes an HTML control element independently of whether a <form> exists.
// Entered or default values are intentionally never copied here (ValueRedacted tracks presence).
type Control struct {
	ComponentID     string   `json:"component_id"`
	FormID          string   `json:"form_id,omitempty"`
	FormAssociation string   `json:"form_association"`
	Tag             string   `json:"tag"`
	Type            string   `json:"type,omitempty"`
	Name            string   `json:"name,omitempty"`
	ID              string   `json:"id,omitempty"`
	Autocomplete    string   `json:"autocomplete,omitempty"`
	Disabled        bool     `json:"disabled"`
	HiddenDeclared  bool     `json:"hidden_declared"`
	Inert           bool     `json:"inert"`
	LabelIDs        []string `json:"label_ids,omitempty"`
	LabelText       string   `json:"label_text,omitempty"`
	ValueRedacted   bool     `json:"value_redacted"`
	FormActionRaw   string   `json:"form_action_raw,omitempty"`
	FormActionURL   string   `json:"form_action_url,omitempty"`
}

// Frame records a declared <iframe> or <frame> element and its explicit content coverage gap.
type Frame struct {
	ComponentID     string `json:"component_id"`
	Tag             string `json:"tag"`
	SrcRaw          string `json:"src_raw,omitempty"`
	SrcResolved     string `json:"src_resolved,omitempty"`
	Name            string `json:"name,omitempty"`
	Title           string `json:"title,omitempty"`
	Sandbox         string `json:"sandbox,omitempty"`
	HiddenDeclared  bool   `json:"hidden_declared"`
	Inert           bool   `json:"inert"`
	ContentCoverage string `json:"content_coverage"`
}

// Script indexes one inline or external <script> occurrence without executing it.
type Script struct {
	ComponentID  string        `json:"component_id"`
	Inline       bool          `json:"inline"`
	DeclaredType string        `json:"declared_type,omitempty"`
	Kind         string        `json:"kind"` // javascript | data_block | other
	SrcRaw       string        `json:"src_raw,omitempty"`
	SrcResolved  string        `json:"src_resolved,omitempty"`
	BodyBytes    int           `json:"body_bytes"`
	BodySHA256   string        `json:"body_sha256,omitempty"`
	Inert        bool          `json:"inert"`
	JSONValid    *bool         `json:"json_valid,omitempty"`
	StaticSyntax *ScriptSyntax `json:"static_syntax,omitempty"`
}

// ScriptSyntax holds bounded, non-executing static lexical findings for an inline JS script.
type ScriptSyntax struct {
	Status          string   `json:"status"`
	Imports         []string `json:"imports,omitempty"`
	LiteralURLs     []string `json:"literal_urls,omitempty"`
	CallNames       []string `json:"call_names,omitempty"`
	HasComputedRefs bool     `json:"has_computed_refs"`
	Truncated       bool     `json:"truncated,omitempty"`
}

// Table summarizes a structured HTML <table> linked to its component ID.
type Table struct {
	ComponentID string     `json:"component_id"`
	Caption     string     `json:"caption,omitempty"`
	Headers     []string   `json:"headers,omitempty"`
	Rows        [][]string `json:"rows,omitempty"`
	Truncated   bool       `json:"truncated,omitempty"`
}

// Media summarizes image/audio/video declarations with resolved URLs and figure captions.
type Media struct {
	ComponentID    string `json:"component_id"`
	Tag            string `json:"tag"`
	SrcRaw         string `json:"src_raw,omitempty"`
	SrcResolved    string `json:"src_resolved,omitempty"`
	Alt            string `json:"alt,omitempty"`
	Caption        string `json:"caption,omitempty"`
	HiddenDeclared bool   `json:"hidden_declared"`
	Inert          bool   `json:"inert"`
}

// MarshalCanonical serializes the document as deterministic indented UTF-8 JSON with a trailing newline.
func (d Document) MarshalCanonical() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(d); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// MarshalCompact serializes the document as a single-line JSON object suitable for JSONL output.
func (d Document) MarshalCompact() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(d); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Validate checks structural invariants and verifies every emitted Span against rawBytes.
func Validate(doc Document, rawBytes []byte) error {
	if doc.Schema != SchemaVersion {
		return fmt.Errorf("unexpected schema %q", doc.Schema)
	}
	if doc.Input.Bytes != len(rawBytes) {
		return fmt.Errorf("input byte length %d != actual %d", doc.Input.Bytes, len(rawBytes))
	}
	if want := sha256Hex(rawBytes); doc.Input.SHA256 != want {
		return fmt.Errorf("input sha256 %q != actual %q", doc.Input.SHA256, want)
	}
	seenIDs := make(map[string]bool, len(doc.Components))
	for i, c := range doc.Components {
		if c.ID == "" {
			return fmt.Errorf("component %d has empty id", i)
		}
		if seenIDs[c.ID] {
			return fmt.Errorf("duplicate component id %q", c.ID)
		}
		seenIDs[c.ID] = true
		if c.ParentID != "" && !seenIDs[c.ParentID] {
			return fmt.Errorf("component %q references unknown or later parent %q", c.ID, c.ParentID)
		}
		if c.Span != nil {
			if err := validateSpan(*c.Span, rawBytes); err != nil {
				return fmt.Errorf("component %q span: %w", c.ID, err)
			}
		}
		for j, tr := range c.TextRuns {
			if tr.Span != nil {
				if err := validateSpan(*tr.Span, rawBytes); err != nil {
					return fmt.Errorf("component %q text_run %d span: %w", c.ID, j, err)
				}
			}
		}
	}
	for i, rel := range doc.Relationships {
		if !seenIDs[rel.FromID] {
			return fmt.Errorf("relationship %d references unknown from_id %q", i, rel.FromID)
		}
		if rel.ToID != "" && !seenIDs[rel.ToID] {
			return fmt.Errorf("relationship %d references unknown to_id %q", i, rel.ToID)
		}
	}
	return nil
}

func validateSpan(sp Span, rawBytes []byte) error {
	if sp.ByteStart < 0 || sp.ByteEnd < sp.ByteStart || sp.ByteEnd > len(rawBytes) {
		return fmt.Errorf("out-of-bounds span [%d,%d) for %d bytes", sp.ByteStart, sp.ByteEnd, len(rawBytes))
	}
	if sp.Precision == "" {
		return errors.New("empty span precision")
	}
	if want := sha256Hex(rawBytes[sp.ByteStart:sp.ByteEnd]); sp.SHA256 != want {
		return fmt.Errorf("span [%d,%d) sha256 %q != slice %q", sp.ByteStart, sp.ByteEnd, sp.SHA256, want)
	}
	return nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
