// Package discover implements clean-room, bounded source discovery, relocation recovery,
// and goal-directed digging emitting deterministic tided.discovery/v1 JSON (docs/design/discovery.md).
package discover

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/policy"
)

const (
	// SchemaVersion identifies the canonical discovery JSON contract.
	SchemaVersion = "tided.discovery/v1"

	ModeProbe    = "probe"
	ModeSurface  = "surface"
	ModeRelocate = "relocate"
	ModeDig      = "dig"

	DefaultMaxDepth    = 2
	MaxDepthLimit      = 5
	DefaultMaxPages    = 25
	MaxPagesLimit      = 100
	DefaultMaxSitemaps = 5
	MaxSitemapsLimit   = 20
	DefaultMaxBytes    = 4 << 20 // 4 MiB
	MinTimeout         = 5 * time.Second
	MaxTimeout         = 300 * time.Second
	DefaultTimeout     = 60 * time.Second
)

// Request configures one bounded discovery run (also serialized over stdin JSON to discover-worker).
type Request struct {
	Mode           string   `json:"mode"`
	SeedURLs       []string `json:"seed_urls"`
	MaxDepth       int      `json:"max_depth,omitempty"`
	MaxPages       int      `json:"max_pages,omitempty"`
	MaxSitemaps    int      `json:"max_sitemaps,omitempty"`
	MaxBytes       int      `json:"max_bytes,omitempty"`
	HostIntervalMS int64    `json:"host_interval_ms,omitempty"`
	SameOrigin     *bool    `json:"same_origin,omitempty"`
	AllowHosts     []string `json:"allow_hosts,omitempty"`
	Match          string   `json:"match,omitempty"`
	ArtifactExts   []string `json:"artifact_exts,omitempty"`
	Driver         string   `json:"driver,omitempty"`
	RenderWaitMS   int      `json:"render_wait_ms,omitempty"`
	BrowserPath    string   `json:"browser_path,omitempty"`
	TimeoutMS      int64    `json:"timeout_ms,omitempty"`
	BaselineLinks  int      `json:"baseline_links,omitempty"`
}

// SameOriginEnabled reports whether host scope defaults to seed origin(s) + explicit AllowHosts.
func (r Request) SameOriginEnabled() bool {
	if r.SameOrigin == nil {
		return true
	}
	return *r.SameOrigin
}

// NormalizeAndValidate applies defaults and rejects out-of-range parameters fail-closed.
func (r Request) NormalizeAndValidate() (Request, error) {
	mode := strings.ToLower(strings.TrimSpace(r.Mode))
	if mode == "" {
		mode = ModeSurface
	}
	switch mode {
	case ModeProbe, ModeSurface, ModeRelocate, ModeDig:
	default:
		return Request{}, fmt.Errorf("mode %q: want probe, surface, relocate, or dig", r.Mode)
	}
	r.Mode = mode

	if len(r.SeedURLs) == 0 {
		return Request{}, errors.New("discover requires at least one seed URL")
	}
	normSeeds := make([]string, 0, len(r.SeedURLs))
	seenSeeds := map[string]bool{}
	for _, raw := range r.SeedURLs {
		nu, err := normalizeHTTPURL(raw)
		if err != nil {
			return Request{}, err
		}
		if !seenSeeds[nu] {
			seenSeeds[nu] = true
			normSeeds = append(normSeeds, nu)
		}
	}
	r.SeedURLs = normSeeds

	if r.MaxDepth < 0 || r.MaxDepth > MaxDepthLimit {
		return Request{}, fmt.Errorf("max_depth %d: want 0..%d", r.MaxDepth, MaxDepthLimit)
	}
	if r.MaxDepth == 0 && r.Mode == ModeDig {
		// Explicit 0 is allowed for dig (inspect seed only); callers wanting default pass DefaultMaxDepth.
	}
	if r.MaxPages < 0 || r.MaxPages > MaxPagesLimit {
		return Request{}, fmt.Errorf("max_pages %d: want 1..%d", r.MaxPages, MaxPagesLimit)
	}
	if r.MaxPages == 0 {
		r.MaxPages = DefaultMaxPages
	}
	if r.MaxSitemaps < 0 || r.MaxSitemaps > MaxSitemapsLimit {
		return Request{}, fmt.Errorf("max_sitemaps %d: want 0..%d", r.MaxSitemaps, MaxSitemapsLimit)
	}
	if r.MaxBytes < 0 {
		return Request{}, fmt.Errorf("max_bytes %d: must be non-negative", r.MaxBytes)
	}
	if r.MaxBytes == 0 {
		r.MaxBytes = DefaultMaxBytes
	}
	if r.HostIntervalMS < 0 {
		return Request{}, fmt.Errorf("host_interval_ms %d: must be non-negative", r.HostIntervalMS)
	}
	if r.RenderWaitMS < 0 || time.Duration(r.RenderWaitMS)*time.Millisecond > fetch.MaxRenderWait {
		return Request{}, fmt.Errorf("render_wait_ms %d: want 0..%d", r.RenderWaitMS, fetch.MaxRenderWait.Milliseconds())
	}
	if r.TimeoutMS == 0 {
		r.TimeoutMS = DefaultTimeout.Milliseconds()
	}
	tDur := time.Duration(r.TimeoutMS) * time.Millisecond
	if tDur < MinTimeout || tDur > MaxTimeout {
		return Request{}, fmt.Errorf("timeout %s: want %s..%s", tDur, MinTimeout, MaxTimeout)
	}

	r.Driver = strings.TrimSpace(r.Driver)
	if r.Driver == "" {
		r.Driver = "http"
	}
	if err := fetch.ValidateDriver(r.Driver); err != nil {
		return Request{}, err
	}

	if strings.TrimSpace(r.Match) != "" {
		if _, err := regexp.Compile(r.Match); err != nil {
			return Request{}, fmt.Errorf("match regex %q: %w", r.Match, err)
		}
	}

	if len(r.AllowHosts) > 0 {
		normHosts := make([]string, 0, len(r.AllowHosts))
		seenH := map[string]bool{}
		for _, h := range r.AllowHosts {
			h = strings.ToLower(strings.TrimSpace(h))
			h = strings.TrimPrefix(strings.TrimPrefix(h, "https://"), "http://")
			h = strings.TrimSuffix(h, "/")
			if h == "" {
				continue
			}
			if strings.ContainsAny(h, "/ \t\r\n@") {
				return Request{}, fmt.Errorf("allow_host %q: invalid hostname", h)
			}
			if !seenH[h] {
				seenH[h] = true
				normHosts = append(normHosts, h)
			}
		}
		sort.Strings(normHosts)
		r.AllowHosts = normHosts
	}

	if len(r.ArtifactExts) > 0 {
		normExts := make([]string, 0, len(r.ArtifactExts))
		seenE := map[string]bool{}
		for _, e := range r.ArtifactExts {
			e = strings.ToLower(strings.TrimSpace(e))
			if e == "" {
				continue
			}
			if !strings.HasPrefix(e, ".") {
				e = "." + e
			}
			if !seenE[e] {
				seenE[e] = true
				normExts = append(normExts, e)
			}
		}
		sort.Strings(normExts)
		r.ArtifactExts = normExts
	}

	if r.SameOrigin == nil {
		t := true
		r.SameOrigin = &t
	}
	return r, nil
}

// RobotsSummary reports the primary origin's robots.txt policy, HTTP outcome, and declared sitemaps.
type RobotsSummary struct {
	Origin       string   `json:"origin"`
	Allowed      bool     `json:"allowed"`
	Status       int      `json:"status,omitempty"`
	ContentType  string   `json:"content_type,omitempty"`
	Outcome      string   `json:"outcome,omitempty"`
	CrawlDelayMS int64    `json:"crawl_delay_ms"`
	Sitemaps     []string `json:"sitemaps"`
	Policy       string   `json:"policy,omitempty"` // "operator_opt_out" when the operator opted the origin out (DR-011)
	Error        string   `json:"error,omitempty"`
}

// Diagnosis summarizes structural observations on the primary seed URL.
type Diagnosis struct {
	InitialStatus    int                  `json:"initial_status"`
	FinalURL         string               `json:"final_url,omitempty"`
	ContentType      string               `json:"content_type,omitempty"`
	ThinSPAShell     bool                 `json:"thin_spa_shell"`
	VisibleTextBytes int                  `json:"visible_text_bytes"`
	StaticLinkCount  int                  `json:"static_link_count"`
	FrameGapCount    int                  `json:"frame_gap_count"`
	RedirectTrace    *fetch.RedirectTrace `json:"redirect_trace,omitempty"`
}

// Candidate is one recommended monitoring target discovered from the seed surface.
type Candidate struct {
	URL                   string `json:"url"`
	Kind                  string `json:"kind"`              // feed | sitemap | links_index | page | pages_prefix | raw_artifact | well_known
	RecommendedShape      string `json:"recommended_shape"` // feed | links | page | pages | raw | json | components
	DiscoveredVia         string `json:"discovered_via"`
	ETagSupported         bool   `json:"etag_supported"`
	LastModifiedSupported bool   `json:"last_modified_supported"`
	ContentType           string `json:"content_type,omitempty"`
	SHA256                string `json:"sha256,omitempty"`
	Title                 string `json:"title,omitempty"`
	Reason                string `json:"reason,omitempty"`
	SitemapFormat         string `json:"sitemap_format,omitempty"`      // xml | xml_gz | news_xml | news_xml_gz | txt | txt_gz | rss | rss_gz | atom | atom_gz | json_feed | json_feed_gz
	LatestPublishedAt     string `json:"latest_published_at,omitempty"` // RFC3339 UTC from <news:publication_date> when present
	NewsItemCount         int    `json:"news_item_count,omitempty"`     // count of Google News <news:news> entries parsed
}

// RelocationCandidate proposes a replacement URL for a 404/410, permanent redirect, or collapsed index.
type RelocationCandidate struct {
	OldURL         string   `json:"old_url"`
	CandidateURL   string   `json:"candidate_url"`
	Status         int      `json:"status"`
	Score          int      `json:"score"`
	MatchSignals   []string `json:"match_signals"`
	ContentType    string   `json:"content_type,omitempty"`
	EvidenceSHA256 string   `json:"evidence_sha256,omitempty"`
}

// APIHint records a non-executing static JavaScript URL/endpoint literal discovered in page scripts.
type APIHint struct {
	URL           string `json:"url"`
	SourceURL     string `json:"source_url"`
	DiscoveredVia string `json:"discovered_via"`
	ByteStart     int    `json:"byte_start,omitempty"`
	ByteEnd       int    `json:"byte_end,omitempty"`
}

// GraphNode records one inspected URL during goal-directed digging.
type GraphNode struct {
	URL              string `json:"url"`
	Depth            int    `json:"depth"`
	Status           int    `json:"status"`
	ContentType      string `json:"content_type,omitempty"`
	Kind             string `json:"kind"`
	Title            string `json:"title,omitempty"`
	VisibleTextBytes int    `json:"visible_text_bytes"`
	LinkCount        int    `json:"link_count"`
	Matched          bool   `json:"matched"`
	SHA256           string `json:"sha256,omitempty"`
}

// GraphEdge records one directed discovery transition between URLs.
type GraphEdge struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Kind  string `json:"kind"` // pagination | content_link | artifact_link | feed_link | redirect
	Label string `json:"label,omitempty"`
}

// SearchSummary records ephemeral upstream seed-search provenance when `tided discover`
// was seeded via `-query` and `-search` (no third-party search snippets are retained).
type SearchSummary struct {
	Provider        string   `json:"provider"`
	Query           string   `json:"query"`
	CandidatesFound int      `json:"candidates_found"`
	FilteredOut     int      `json:"filtered_out,omitempty"`
	SeedsSelected   []string `json:"seeds_selected"`
}

// Report is the canonical tided.discovery/v1 output document.
type Report struct {
	Schema               string                `json:"schema"`
	Mode                 string                `json:"mode"`
	SeedURLs             []string              `json:"seed_urls"`
	Driver               string                `json:"driver"`
	Search               *SearchSummary        `json:"search,omitempty"`
	Robots               RobotsSummary         `json:"robots"`
	Diagnosis            Diagnosis             `json:"diagnosis"`
	Candidates           []Candidate           `json:"candidates"`
	RelocationCandidates []RelocationCandidate `json:"relocation_candidates"`
	APIHints             []APIHint             `json:"api_hints"`
	EscalationHints      []string              `json:"escalation_hints"`
	Nodes                []GraphNode           `json:"nodes"`
	Edges                []GraphEdge           `json:"edges"`
	LimitsHit            []string              `json:"limits_hit"`
	Error                string                `json:"error,omitempty"`
}

func newReport(req Request) Report {
	return Report{
		Schema:   SchemaVersion,
		Mode:     req.Mode,
		SeedURLs: append([]string{}, req.SeedURLs...),
		Driver:   req.Driver,
		Robots: RobotsSummary{
			Sitemaps: []string{},
		},
		Candidates:           []Candidate{},
		RelocationCandidates: []RelocationCandidate{},
		APIHints:             []APIHint{},
		EscalationHints:      []string{},
		Nodes:                []GraphNode{},
		Edges:                []GraphEdge{},
		LimitsHit:            []string{},
	}
}

// MarshalCanonical serializes Report as deterministic indented UTF-8 JSON with a trailing newline.
func (r Report) MarshalCanonical() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(r); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// EmitTOML synthesizes a reviewable tided.toml proposal from discovered Candidates (never writes disk).
func (r Report) EmitTOML(projectName string) string {
	proj := sanitizeModuleSlug(projectName)
	if proj == "" && r.Search != nil && strings.TrimSpace(r.Search.Query) != "" {
		proj = sanitizeModuleSlug(r.Search.Query)
		if len(proj) > 40 {
			proj = strings.Trim(proj[:40], "-")
		}
	}
	if proj == "" {
		if len(r.SeedURLs) > 0 {
			if u, err := url.Parse(r.SeedURLs[0]); err == nil && u.Hostname() != "" {
				proj = sanitizeModuleSlug(u.Hostname())
			}
		}
		if proj == "" {
			proj = "discovered"
		}
	}

	var b strings.Builder
	b.WriteString("# Proposed by `tided discover` — review before adopting into tided.toml.\n")
	b.WriteString("[project]\n")
	fmt.Fprintf(&b, "name = %q\n\n", proj)
	b.WriteString("[budget]\n")
	b.WriteString("bytes_per_fetch = \"4MB\"\n")
	b.WriteString("bytes_per_read = \"64KB\"\n")
	b.WriteString("tokens_per_read = 16384\n")
	b.WriteString("tokens_per_day = 400000\n")

	used := map[string]int{}
	emitted := 0
	for _, c := range r.Candidates {
		if c.Kind == "sitemap" {
			// Sitemaps are discovery indexes; still emit if no higher-priority feed/links/page exists.
			if emitted > 0 {
				continue
			}
		}
		shape := c.RecommendedShape
		if shape == "" {
			shape = "page"
		}
		base := moduleSlugFromURL(c.URL, c.Kind)
		used[base]++
		name := base
		if used[base] > 1 {
			name = fmt.Sprintf("%s-%d", base, used[base])
		}
		b.WriteString("\n[[module]]\n")
		fmt.Fprintf(&b, "name = %q\n", name)
		fmt.Fprintf(&b, "source = %q\n", c.URL)
		fmt.Fprintf(&b, "shape = %q\n", shape)
		b.WriteString("schedule = \"24h\"\n")
		emitted++
	}
	if emitted == 0 && len(r.RelocationCandidates) > 0 {
		top := r.RelocationCandidates[0]
		name := moduleSlugFromURL(top.CandidateURL, "relocated")
		b.WriteString("\n[[module]]\n")
		fmt.Fprintf(&b, "name = %q\n", name)
		fmt.Fprintf(&b, "source = %q\n", top.CandidateURL)
		b.WriteString("shape = \"links\"\n")
		b.WriteString("schedule = \"24h\"\n")
	}
	return b.String()
}

// PolicyFeatureRow exports deterministic graphula/v1-compatible signals from this discovery Report (R-50).
// Unobserved dimensions (for example HTML metrics when the seed returned 404 or was disallowed) are
// exported strictly as JSON null (nil), never fabricated zero values.
func (r Report) PolicyFeatureRow(id string) policy.FeatureRow {
	if strings.TrimSpace(id) == "" {
		if len(r.SeedURLs) > 0 {
			id = r.SeedURLs[0]
		} else {
			id = "discover"
		}
	}
	intStr := func(v int) *string {
		s := strconv.Itoa(v)
		return &s
	}

	feedCount := 0
	sitemapCount := len(r.Robots.Sitemaps)
	for _, c := range r.Candidates {
		if c.Kind == "feed" {
			feedCount++
		}
	}

	htmlObserved := r.Diagnosis.InitialStatus >= 200 && r.Diagnosis.InitialStatus < 300 &&
		(r.Diagnosis.ContentType == "" || strings.Contains(r.Diagnosis.ContentType, "html"))

	params := map[string]*string{
		"robots_status":      nil,
		"http_status":        nil,
		"feed_count":         intStr(feedCount),
		"sitemap_count":      intStr(sitemapCount),
		"candidate_count":    intStr(len(r.Candidates)),
		"relocation_count":   intStr(len(r.RelocationCandidates)),
		"js_api_hint_count":  nil,
		"frame_gap_count":    nil,
		"visible_text_bytes": nil,
		"static_link_count":  nil,
	}
	if r.Robots.Status > 0 {
		params["robots_status"] = intStr(r.Robots.Status)
	}
	if r.Diagnosis.InitialStatus > 0 {
		params["http_status"] = intStr(r.Diagnosis.InitialStatus)
	}
	if htmlObserved {
		params["js_api_hint_count"] = intStr(len(r.APIHints))
		params["frame_gap_count"] = intStr(r.Diagnosis.FrameGapCount)
		params["visible_text_bytes"] = intStr(r.Diagnosis.VisibleTextBytes)
		params["static_link_count"] = intStr(r.Diagnosis.StaticLinkCount)
	}

	thinSPA := "unknown"
	if htmlObserved {
		if r.Diagnosis.ThinSPAShell {
			thinSPA = "true"
		} else {
			thinSPA = "false"
		}
	}
	robotsAllowed := "false"
	if r.Robots.Allowed {
		robotsAllowed = "true"
	}
	robotsOutcome := strings.TrimSpace(r.Robots.Outcome)
	if robotsOutcome == "" {
		robotsOutcome = "unknown"
	}

	// robots_policy says whether the counts below were gathered with robots.txt enforced or with a
	// check skipped by the operator opt-out (DR-011), so a graph can tell the two apart.
	robotsPolicy := "enforced"
	if r.Robots.Policy != "" {
		robotsPolicy = r.Robots.Policy
	}

	return policy.FeatureRow{
		ID: id,
		Circumstances: map[string]string{
			"mode":           r.Mode,
			"driver":         r.Driver,
			"robots_allowed": robotsAllowed,
			"robots_outcome": robotsOutcome,
			"robots_policy":  robotsPolicy,
			"thin_spa_shell": thinSPA,
		},
		Params: params,
	}
}

func normalizeHTTPURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("invalid URL %q: %w", raw, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%s: unsupported URL scheme or host", raw)
	}
	if u.User != nil {
		return "", fmt.Errorf("%s: URLs with embedded credentials are not permitted", raw)
	}
	u.Scheme = scheme
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String(), nil
}

func sanitizeModuleSlug(raw string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

func moduleSlugFromURL(rawURL, kind string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return sanitizeModuleSlug(kind)
	}
	trimmed := strings.Trim(u.Path, "/")
	if trimmed == "" {
		if kind != "" {
			return sanitizeModuleSlug(u.Hostname() + "-" + kind)
		}
		return sanitizeModuleSlug(u.Hostname())
	}
	return sanitizeModuleSlug(trimmed)
}
