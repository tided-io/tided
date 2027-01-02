// Package envelope is the read contract of docs/DESIGN.md §6.2: content travels with its freshness.
package envelope

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tided-io/tided/internal/budget"
	"github.com/tided-io/tided/internal/store"
)

// SchemaVersion identifies the canonical TIDED read envelope JSON contract.
const SchemaVersion = "tided.envelope/v1"

// Framing modes defined in DR-008.
const (
	FramingNone      = "none"
	FramingDelimited = "delimited"
)

// Envelope is what every read returns, as JSON in a text block, so the freshness fields survive
// any client that shows only text.
type Envelope struct {
	Schema            string   `json:"schema,omitempty"`
	LastAttempt       string   `json:"last_attempt,omitempty"`
	NextAttempt       string   `json:"next_attempt,omitempty"`
	Errors            []string `json:"errors,omitempty"`
	URI               string   `json:"uri"`
	Source            string   `json:"source,omitempty"`
	SHA256            string   `json:"sha256,omitempty"`
	ContentRootSHA256 string   `json:"content_root_sha256,omitempty"`
	ContentType       string   `json:"content_type,omitempty"`
	Binary            bool     `json:"binary,omitempty"`
	FreshAsOf         string   `json:"fresh_as_of"`
	ChangedSince      string   `json:"changed_since,omitempty"`
	SourceAsOf        string   `json:"source_as_of,omitempty"`
	SourceAsOfBasis   string   `json:"source_as_of_basis,omitempty"`
	FreshnessTier     string   `json:"freshness_tier,omitempty"`
	Silent            bool     `json:"silent,omitempty"`
	RobotsPolicy      string   `json:"robots_policy,omitempty"` // "operator_opt_out" when the stored fetch skipped a robots.txt check (DR-011)
	Stale             bool     `json:"stale"`
	Exposure          string   `json:"exposure,omitempty"`
	Framing           string   `json:"framing,omitempty"`
	DelimiterID       string   `json:"delimiter_id,omitempty"`
	ContentAltered    bool     `json:"content_altered,omitempty"`
	Neutralized       int      `json:"neutralized,omitempty"`
	Bytes             int      `json:"bytes"`
	TokensEstimate    int      `json:"tokens_estimate"`
	Truncated         bool     `json:"truncated"`
	Refused           string   `json:"refused,omitempty"`
	Content           string   `json:"content"`
}

// DefaultMaxBytes is bytes_per_read when no project budget ceiling is set.
const DefaultMaxBytes = 256 << 10

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// Estimate is the token estimate for text: bytes/4, calibrated per mimeType in docs/findings-m0.md.
func Estimate(n int) int {
	if n <= 0 {
		return 0
	}
	return (n + 3) / 4
}

// IsBinary reports whether stored content should be treated as opaque binary data rather than text.
// Binary payloads (such as PDFs, archives, images, or invalid UTF-8 with NUL bytes) carry their
// digest, byte length, source, and MIME type in the envelope without dumping raw bytes as text.
func IsBinary(mimeType string, content []byte) bool {
	ct := strings.ToLower(strings.TrimSpace(mimeType))
	if i := strings.Index(ct, ";"); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	switch {
	case ct == "application/pdf",
		ct == "application/octet-stream",
		ct == "application/zip",
		ct == "application/gzip",
		ct == "application/x-gzip",
		ct == "application/x-tar",
		ct == "application/wasm",
		ct == "application/vnd.ms-excel",
		ct == "application/msword",
		strings.HasPrefix(ct, "application/vnd.openxmlformats-"),
		strings.HasPrefix(ct, "audio/"),
		strings.HasPrefix(ct, "video/"),
		strings.HasPrefix(ct, "font/"):
		return true
	case strings.HasPrefix(ct, "image/") && ct != "image/svg+xml":
		return true
	}
	if len(content) == 0 {
		return false
	}
	sample := content
	if len(sample) > 8192 {
		sample = sample[:8192]
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return true
	}
	if bytes.HasPrefix(content, []byte("%PDF-")) {
		return true
	}
	return !utf8.Valid(content)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Build makes the envelope for a slice of the module's stored content without an explicit MIME type.
func Build(uri string, m store.Module, content []byte, start, maxBytes int) Envelope {
	return BuildWithMeta(uri, m, content, "", start, maxBytes)
}

func sliceUTF8(content []byte, start, maxBytes int) ([]byte, bool) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if start < 0 {
		start = 0
	}
	if start > len(content) {
		start = len(content)
	}
	// If start lands mid-rune on a UTF-8 continuation byte, advance to the next rune boundary.
	for start > 0 && start < len(content) && (content[start]&0xc0) == 0x80 {
		start++
	}
	end := min(start+maxBytes, len(content))
	// If end splits a multi-byte UTF-8 rune, step back to the rune's start so output stays valid UTF-8.
	if end < len(content) {
		for end > start && (content[end]&0xc0) == 0x80 {
			end--
		}
		if end > start {
			if r, size := utf8.DecodeLastRune(content[start:end]); r == utf8.RuneError && size == 1 {
				end--
			}
		}
	}
	return content[start:end], start > 0 || end < len(content)
}

// ForVersion returns e describing one retained version: its robots_policy is the version's own,
// the policy of the fetch that produced or last confirmed that version, and not the policy of the
// module's most recent fetch (DR-011). Its source date is the one it was captured with (DR-007).
func (e Envelope) ForVersion(v store.VersionSummary) Envelope {
	e.RobotsPolicy = v.RobotsPolicy
	e.SourceAsOf, e.SourceAsOfBasis = fmtTime(v.SourceAsOf), v.SourceAsOfBasis
	return e
}

// BuildWithMeta makes the envelope for a slice of stored content, attaching source, SHA-256 digest,
// freshness clocks, and MIME content type, and withholding raw bytes when the payload is binary.
func BuildWithMeta(uri string, m store.Module, content []byte, mimeType string, start, maxBytes int) Envelope {
	s := store.GetState(m.Project, m.Name)
	ct := strings.ToLower(strings.TrimSpace(mimeType))
	if i := strings.Index(ct, ";"); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	exposure := ""
	if m.Exposure != "" && m.Exposure != "default" {
		exposure = m.Exposure
	}
	freshTier := ""
	silent := false
	if m.Freshness != nil {
		ev := store.EvaluateFreshness(m, s, time.Now().UTC())
		freshTier = ev.Tier
		silent = ev.Silent
	}
	digest := sha256Hex(content)
	if IsBinary(ct, content) {
		return Envelope{
			Schema:            SchemaVersion,
			LastAttempt:       fmtTime(s.LastAttempt),
			NextAttempt:       fmtTime(s.NextAttempt),
			Errors:            s.Errors,
			URI:               uri,
			Source:            m.Source,
			SHA256:            digest,
			ContentRootSHA256: s.ContentRootSHA256,
			ContentType:       ct,
			Binary:            true,
			FreshAsOf:         fmtTime(s.FreshAsOf),
			ChangedSince:      fmtTime(s.ChangedSince),
			SourceAsOf:        fmtTime(s.SourceAsOf),
			SourceAsOfBasis:   s.SourceAsOfBasis,
			RobotsPolicy:      s.RobotsPolicy,
			FreshnessTier:     freshTier,
			Silent:            silent,
			Stale:             store.Stale(m, s),
			Exposure:          exposure,
			Framing:           FramingNone,
			Bytes:             len(content),
			TokensEstimate:    0,
			Truncated:         false,
			Content:           "",
		}
	}
	slice, truncated := sliceUTF8(content, start, maxBytes)
	return Envelope{
		Schema:            SchemaVersion,
		LastAttempt:       fmtTime(s.LastAttempt),
		NextAttempt:       fmtTime(s.NextAttempt),
		Errors:            s.Errors,
		URI:               uri,
		Source:            m.Source,
		SHA256:            digest,
		ContentRootSHA256: s.ContentRootSHA256,
		ContentType:       ct,
		FreshAsOf:         fmtTime(s.FreshAsOf),
		ChangedSince:      fmtTime(s.ChangedSince),
		SourceAsOf:        fmtTime(s.SourceAsOf),
		SourceAsOfBasis:   s.SourceAsOfBasis,
		RobotsPolicy:      s.RobotsPolicy,
		FreshnessTier:     freshTier,
		Silent:            silent,
		Stale:             store.Stale(m, s),
		Exposure:          exposure,
		Framing:           FramingNone,
		Bytes:             len(content),
		TokensEstimate:    Estimate(len(slice)),
		Truncated:         truncated,
		Content:           string(slice),
	}
}

func (e Envelope) JSON() string {
	b, _ := json.MarshalIndent(e, "", " ")
	return string(b)
}

// Ceilings returns the project's ceilings from its stored budget, defaults where unset.
func Ceilings(project string) budget.Ceilings {
	b := store.GetBudget(project)
	c, err := budget.Parse(b.BytesPerFetch, b.BytesPerRead, b.TokensPerRead, b.TokensPerDay)
	if err != nil {
		return budget.Defaults
	}
	return c
}

// Read applies the project's ceilings for the named harness without an explicit MIME type.
func Read(uri string, m store.Module, content []byte, start, requested int, harness string) Envelope {
	return ReadWithMeta(uri, m, content, "", start, requested, harness)
}

// ReadWithMeta is the CLI/operator read path: it applies the project's ceilings for the named
// harness, slices or refuses, keeps binary payloads metadata-only, and charges the day's counter.
// Untrusted transports (such as MCP) must call ReadWithOptions(..., allowRaw=false) so client-supplied
// harness names cannot bypass exposure=structured.
func ReadWithMeta(uri string, m store.Module, content []byte, mimeType string, start, requested int, harness string) Envelope {
	return ReadWithOptions(uri, m, content, mimeType, start, requested, harness, true)
}

// ReadWithOptions enforces exposure policy (before budget accounting) and project read ceilings.
// When allowRaw is false and m.Exposure == "structured", any raw-prose URI returns a refusal
// envelope (refused="exposure_structured", content="", truncated=true) regardless of harness name.
func ReadWithOptions(uri string, m store.Module, content []byte, mimeType string, start, requested int, harness string, allowRaw bool) Envelope {
	return ReadUnder(Ceilings(m.Project), uri, m, content, mimeType, start, requested, harness, allowRaw)
}

// ReadUnder is ReadWithOptions with the ceilings named by the caller instead of those of the
// module's own project. The fetch tool reads a page from the scratch project on behalf of the
// project the server serves, and that project's budget is the one that bounds the answer.
func ReadUnder(c budget.Ceilings, uri string, m store.Module, content []byte, mimeType string, start, requested int, harness string, allowRaw bool) Envelope {
	if m.Exposure == "structured" && !allowRaw && IsRawProseURI(uri) {
		e := BuildWithMeta(uri, m, content, mimeType, 0, 1)
		e.Content = ""
		e.TokensEstimate = 0
		e.Truncated = true
		e.Refused = "exposure_structured"
		return e
	}
	now := time.Now().UTC()
	d := budget.Decide(c, harness, now, requested, Estimate)
	if d.Refused != "" {
		e := BuildWithMeta(uri, m, content, mimeType, 0, 1)
		e.Content, e.Truncated, e.Refused = "", true, d.Refused
		return e
	}
	e := BuildWithMeta(uri, m, content, mimeType, start, d.MaxBytes)
	if !e.Binary && len(e.Content) > 0 {
		_ = budget.Charge(harness, now, Estimate(len(e.Content)))
	}
	return e
}

// IsRawProsePath reports whether a stored module path refers to a raw-prose artifact ("raw",
// "raw.*", anything nested under "raw/", or a traversal segment "..") after canonicalization.
func IsRawProsePath(rawPath string) bool {
	s := strings.ReplaceAll(rawPath, "\\", "/")
	if unesc, err := url.PathUnescape(s); err == nil {
		s = strings.ReplaceAll(unesc, "\\", "/")
	}
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	// Check segments both before and after path.Clean so "raw/a/.." cannot disguise "raw".
	for _, candidate := range []string{s, path.Clean("/" + s)} {
		for _, seg := range strings.Split(strings.Trim(candidate, "/"), "/") {
			if seg == "" || seg == "." {
				continue
			}
			low := strings.ToLower(seg)
			if low == "raw" || strings.HasPrefix(low, "raw.") || low == ".." {
				return true
			}
		}
	}
	return false
}

// IsRawProseURI reports whether a TIDED URI or bare stored path targets a raw-prose artifact.
// For tided://<project>/<module>/<path...>, only <path...> is inspected so a module literally
// named "raw" reading "index" (tided://p/raw/index) does not false-positive.
func IsRawProseURI(uri string) bool {
	norm := strings.ReplaceAll(strings.TrimSpace(uri), "\\", "/")
	if norm == "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(norm), "tided://") {
		u, err := url.Parse(norm)
		if err != nil {
			return true // fail closed on malformed tided:// URI
		}
		// u.Path is "/<module>/<stored-path...>" (host is <project>).
		trimmed := strings.TrimPrefix(strings.ReplaceAll(u.Path, "\\", "/"), "/")
		slash := strings.IndexByte(trimmed, '/')
		if slash < 0 {
			// No file path after module name (e.g. "tided://p/raw").
			return false
		}
		return IsRawProsePath(trimmed[slash+1:])
	}
	return IsRawProsePath(norm)
}
