// Package policy exports deterministic, graph-ready feature rows from TIDED's local store
// and optionally evaluates them through an operator-installed external graphula binary
// inside an isolated subprocess (docs/design/formula-policy-gates.md, DR-006).
package policy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/freshness"
	"github.com/tided-io/tided/internal/pagecomp"
	"github.com/tided-io/tided/internal/store"
)

const (
	// FeaturesSchema identifies TIDED's canonical policy feature JSONL row contract.
	FeaturesSchema = "tided.policy-features/v1"
	// GraphulaSchema identifies the public graphula/v1 JSON graph IR schema.
	GraphulaSchema = "graphula/v1"
)

// FeatureRow is one deterministic, graphula/v1-compatible JSONL input record exported
// from a stored TIDED module. Numeric params are encoded as exact decimal integer strings
// when observed and as JSON null (nil) when unobserved, not_requested, unsupported, or
// omitted by disabled opt-in tools.
type FeatureRow struct {
	ID            string             `json:"id"`
	Circumstances map[string]string  `json:"circumstances"`
	Params        map[string]*string `json:"params"`
	Uncertainty   map[string]string  `json:"uncertainty,omitempty"`
}

// MarshalCompact encodes one FeatureRow as a single deterministic JSON line (with trailing newline).
func (r FeatureRow) MarshalCompact() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(r); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// GraphParamSpec holds the minimal parameter declaration read from a graphula/v1 JSON file.
type GraphParamSpec struct {
	Name string `json:"name"`
}

// GraphCircSpec holds the minimal circumstance declaration read from a graphula/v1 JSON file.
type GraphCircSpec struct {
	Name   string   `json:"name"`
	Values []string `json:"values,omitempty"`
}

// GraphSpec captures the declared inputs of a graphula/v1 graph using stdlib JSON only
// (zero compile-time dependency on any external policy engine).
type GraphSpec struct {
	Schema        string           `json:"schema"`
	ID            string           `json:"id"`
	Params        []GraphParamSpec `json:"params"`
	Circumstances []GraphCircSpec  `json:"circumstances"`
}

// MaxGraphBytes caps a graphula/v1 graph file TIDED reads (1 MiB). The shipped graphs are a few
// kilobytes; the cap keeps a wrong path, such as a log or a device, from being read whole.
const MaxGraphBytes = 1 << 20

// LoadGraphSpec reads and validates the header and declared inputs of a graphula/v1 JSON graph
// file. The path must name a regular file of at most MaxGraphBytes.
func LoadGraphSpec(path string) (GraphSpec, error) {
	info, err := os.Stat(path)
	if err != nil {
		return GraphSpec{}, fmt.Errorf("read graph %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return GraphSpec{}, fmt.Errorf("read graph %q: want a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return GraphSpec{}, fmt.Errorf("read graph %q: %w", path, err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxGraphBytes+1))
	if err != nil {
		return GraphSpec{}, fmt.Errorf("read graph %q: %w", path, err)
	}
	if len(b) > MaxGraphBytes {
		return GraphSpec{}, fmt.Errorf("read graph %q: larger than %d bytes", path, MaxGraphBytes)
	}
	var spec GraphSpec
	if err := json.Unmarshal(b, &spec); err != nil {
		return GraphSpec{}, fmt.Errorf("parse graph %q: %w", path, err)
	}
	if spec.Schema != GraphulaSchema {
		return GraphSpec{}, fmt.Errorf("graph %q has schema %q, want %q", path, spec.Schema, GraphulaSchema)
	}
	if strings.TrimSpace(spec.ID) == "" {
		return GraphSpec{}, fmt.Errorf("graph %q missing id", path)
	}
	return spec, nil
}

// ProjectRow restricts a FeatureRow's circumstances and params keys to those declared by
// every provided GraphSpec (intersection across specs). Declared params not observed in
// row remain explicitly nil (JSON null) so missingness never silently defaults to zero.
func ProjectRow(row FeatureRow, specs ...GraphSpec) FeatureRow {
	if len(specs) == 0 {
		return row
	}
	paramNames := intersectParamNames(specs)
	circNames := intersectCircNames(specs)

	out := FeatureRow{
		ID:            row.ID,
		Circumstances: make(map[string]string, len(circNames)),
		Params:        make(map[string]*string, len(paramNames)),
	}
	for _, k := range circNames {
		if v, ok := row.Circumstances[k]; ok {
			out.Circumstances[k] = v
		}
	}
	for _, k := range paramNames {
		if v, ok := row.Params[k]; ok {
			out.Params[k] = v
		} else {
			out.Params[k] = nil
		}
	}
	if len(row.Uncertainty) > 0 {
		u := make(map[string]string, len(paramNames))
		for _, k := range paramNames {
			if v, ok := row.Uncertainty[k]; ok {
				u[k] = v
			}
		}
		if len(u) > 0 {
			out.Uncertainty = u
		}
	}
	return out
}

func intersectParamNames(specs []GraphSpec) []string {
	counts := map[string]int{}
	for _, s := range specs {
		seen := map[string]bool{}
		for _, p := range s.Params {
			if p.Name != "" && !seen[p.Name] {
				seen[p.Name] = true
				counts[p.Name]++
			}
		}
	}
	var out []string
	for k, n := range counts {
		if n == len(specs) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func intersectCircNames(specs []GraphSpec) []string {
	counts := map[string]int{}
	for _, s := range specs {
		seen := map[string]bool{}
		for _, c := range s.Circumstances {
			if c.Name != "" && !seen[c.Name] {
				seen[c.Name] = true
				counts[c.Name]++
			}
		}
	}
	var out []string
	for k, n := range counts {
		if n == len(specs) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func int64Ptr(v int64) *string {
	s := strconv.FormatInt(v, 10)
	return &s
}

func uint64Ptr(v uint64) *string {
	s := strconv.FormatUint(v, 10)
	return &s
}

func intPtr(v int) *string {
	s := strconv.Itoa(v)
	return &s
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func isObservedCoverage(status string) bool {
	return status == pagecomp.CoverageComplete || status == pagecomp.CoveragePartial
}

func effectiveDriver(m store.Module) string {
	if s := strings.TrimSpace(m.Driver); s != "" {
		return s
	}
	if m.Render {
		return "chrome"
	}
	return "http"
}

func effectiveCapture(m store.Module) string {
	if s := strings.TrimSpace(m.Capture); s != "" {
		return s
	}
	return fetch.CaptureSnapshot
}

type schemaPeek struct {
	Schema string `json:"schema"`
}

// ExtractModule builds one canonical FeatureRow from a stored module's manifest,
// freshness state, and latest stored version artifacts.
func ExtractModule(m store.Module) FeatureRow {
	return extractModuleAt(m, time.Now().UTC())
}

func extractModuleAt(m store.Module, now time.Time) FeatureRow {
	st := store.GetState(m.Project, m.Name)
	paths := store.Paths(m.Project, m.Name)
	pathSet := make(map[string]bool, len(paths))
	for _, p := range paths {
		pathSet[p] = true
	}

	sched, _ := time.ParseDuration(m.Schedule)
	compFresh, err := freshness.Compile(m.Freshness, sched)
	if err != nil {
		compFresh, _ = freshness.Compile(nil, sched)
	}
	verTime, _ := store.LatestVersionTime(m.Project, m.Name)
	fEval := compFresh.Evaluate(freshness.EvalInput{
		Now:                 now,
		Schedule:            sched,
		FreshAsOf:           st.FreshAsOf,
		ChangedSince:        st.ChangedSince,
		VersionCapturedAt:   verTime,
		SourceAsOf:          st.SourceAsOf,
		LastAttempt:         st.LastAttempt,
		InvalidatedAt:       st.InvalidatedAt,
		HasErrors:           len(st.Errors) > 0,
		ConsecutiveFailures: st.ConsecutiveFailures,
	})

	isStale := fEval.Tier != freshness.TierFresh
	if m.Freshness == nil {
		isStale = store.Stale(m, st)
	}

	circ := map[string]string{
		"shape":                   m.Shape,
		"capture":                 effectiveCapture(m),
		"driver":                  effectiveDriver(m),
		"representation":          "none",
		"coverage_status":         "unparsed",
		"redirect_trace_captured": "false",
		"screenshot_captured":     boolStr(pathSet["screenshot.png"]),
		"stale":                   boolStr(isStale),
		"has_errors":              boolStr(len(st.Errors) > 0),
		"has_changed":             boolStr(!st.ChangedSince.IsZero()),
		"freshness_tier":          fEval.Tier,
		"trigger_mode":            fEval.TriggerMode,
		"active_now":              boolStr(fEval.ActiveNow),
		"stale_by_event":          boolStr(fEval.StaleByEvent),
		"silent":                  boolStr(fEval.Silent),
		"recipe_driver":           "none",
		"recipe_requires_js":      "false",
		"recipe_escalated":        "false",
		"recipe_origin":           "none",
	}
	var recipeWaitMS, recipeConsecOK *string
	if st.Recipe != nil {
		if st.Recipe.Driver != "" {
			circ["recipe_driver"] = st.Recipe.Driver
		}
		circ["recipe_requires_js"] = boolStr(st.Recipe.RequiresJS)
		circ["recipe_escalated"] = boolStr(st.Recipe.EscalatedFrom != "")
		if st.Recipe.Criteria.Origin != "" {
			circ["recipe_origin"] = st.Recipe.Criteria.Origin
		}
		if d, derr := fetch.ValidateRenderWait(st.Recipe.RenderWait); derr == nil && d > 0 {
			recipeWaitMS = int64Ptr(d.Milliseconds())
		}
		if st.Recipe.Criteria.ConsecutiveOK > 0 {
			recipeConsecOK = intPtr(st.Recipe.Criteria.ConsecutiveOK)
		}
	}

	var freshAgeS, activeAgeS, sourceAgeS *string
	if fEval.FreshAge != nil {
		freshAgeS = int64Ptr(int64(*fEval.FreshAge / time.Second))
	}
	if fEval.ActiveAge != nil {
		activeAgeS = int64Ptr(int64(*fEval.ActiveAge / time.Second))
	}
	if fEval.SourceAge != nil {
		ageSec := int64(*fEval.SourceAge / time.Second)
		if ageSec < 0 {
			ageSec = 0
		}
		sourceAgeS = int64Ptr(ageSec)
	} else if !st.SourceAsOf.IsZero() {
		ageSec := int64(now.Sub(st.SourceAsOf) / time.Second)
		if ageSec < 0 {
			ageSec = 0
		}
		sourceAgeS = int64Ptr(ageSec)
	}

	params := map[string]*string{
		"versions":                    intPtr(st.Versions),
		"error_count":                 intPtr(len(st.Errors)),
		"consecutive_failures":        intPtr(st.ConsecutiveFailures),
		"active_window_mask":          uint64Ptr(fEval.PackedMask),
		"fresh_age_s":                 freshAgeS,
		"active_age_s":                activeAgeS,
		"source_age_s":                sourceAgeS,
		"http_status":                 nil,
		"raw_bytes":                   nil,
		"components_emitted":          nil,
		"inferred_nodes":              nil,
		"parse_repairs":               nil,
		"text_runs_count":             nil,
		"links_count":                 nil,
		"controls_count":              nil,
		"frames_count":                nil,
		"scripts_count":               nil,
		"script_syntax_hits":          nil,
		"tables_count":                nil,
		"media_count":                 nil,
		"redirect_hops":               nil,
		"meta_refresh_count":          nil,
		"js_redirect_indicator_count": nil,
		"recipe_render_wait_ms":       recipeWaitMS,
		"recipe_consecutive_ok":       recipeConsecOK,
	}

	if len(paths) == 0 {
		return FeatureRow{
			ID:            m.Project + "/" + m.Name,
			Circumstances: circ,
			Params:        params,
		}
	}

	var compDoc *pagecomp.Document

	if pathSet[store.Path] {
		if indexBytes, _, err := store.LatestPath(m.Project, m.Name, store.Path); err == nil {
			var peek schemaPeek
			_ = json.Unmarshal(indexBytes, &peek)
			switch peek.Schema {
			case fetch.CapturePackageSchema:
				var pkg fetch.CapturePackageManifest
				if err := json.Unmarshal(indexBytes, &pkg); err == nil {
					if pkg.Driver != "" {
						circ["driver"] = pkg.Driver
					}
					if pkg.Representation != "" {
						circ["representation"] = pkg.Representation
					}
					if pkg.HTTPStatus > 0 {
						params["http_status"] = intPtr(pkg.HTTPStatus)
					}
					params["raw_bytes"] = intPtr(pkg.Features.RawBytes)
					if pkg.Features.ScreenshotCaptured {
						circ["screenshot_captured"] = "true"
					}
				}
			case fetch.CaptureScreenshotSchema:
				var shot fetch.CaptureScreenshotManifest
				if err := json.Unmarshal(indexBytes, &shot); err == nil {
					if shot.Driver != "" {
						circ["driver"] = shot.Driver
					}
					params["raw_bytes"] = intPtr(shot.Screenshot.Bytes)
					circ["screenshot_captured"] = "true"
				}
			case pagecomp.SchemaVersion:
				var doc pagecomp.Document
				if err := json.Unmarshal(indexBytes, &doc); err == nil {
					compDoc = &doc
				}
			default:
				params["raw_bytes"] = intPtr(len(indexBytes))
			}
		}
	}

	if compDoc == nil && pathSet["components.json"] {
		if compBytes, _, err := store.LatestPath(m.Project, m.Name, "components.json"); err == nil {
			var doc pagecomp.Document
			if err := json.Unmarshal(compBytes, &doc); err == nil && doc.Schema == pagecomp.SchemaVersion {
				compDoc = &doc
			}
		}
	}

	if compDoc != nil {
		applyPageComponents(compDoc, circ, params)
	}

	if pathSet["redirects.json"] {
		if traceBytes, _, err := store.LatestPath(m.Project, m.Name, "redirects.json"); err == nil {
			var tr fetch.RedirectTrace
			if err := json.Unmarshal(traceBytes, &tr); err == nil && tr.Schema == fetch.RedirectTraceSchema {
				circ["redirect_trace_captured"] = "true"
				params["redirect_hops"] = intPtr(tr.HopCount)
				params["meta_refresh_count"] = intPtr(len(tr.MetaRefreshTargets))
				params["js_redirect_indicator_count"] = intPtr(len(tr.JSRedirectIndicators))
				if params["http_status"] == nil && len(tr.Hops) > 0 {
					last := tr.Hops[len(tr.Hops)-1]
					if last.Status > 0 {
						params["http_status"] = intPtr(last.Status)
					}
				}
			}
		}
	}

	if params["raw_bytes"] == nil {
		if _, sz, ok := store.LatestMeta(m.Project, m.Name); ok {
			params["raw_bytes"] = intPtr(sz)
		}
	}

	return FeatureRow{
		ID:            m.Project + "/" + m.Name,
		Circumstances: circ,
		Params:        params,
	}
}

func applyPageComponents(doc *pagecomp.Document, circ map[string]string, params map[string]*string) {
	if doc.Input.Representation != "" {
		circ["representation"] = doc.Input.Representation
	}
	if doc.Coverage.Status != "" {
		circ["coverage_status"] = doc.Coverage.Status
	}
	if params["raw_bytes"] == nil {
		params["raw_bytes"] = intPtr(doc.Input.Bytes)
	}
	// Honest missingness: unsupported/unavailable documents leave all structural counts null.
	if !isObservedCoverage(doc.Coverage.Status) {
		return
	}

	params["components_emitted"] = intPtr(doc.Coverage.Stats.ComponentsEmitted)
	params["inferred_nodes"] = intPtr(doc.Coverage.Stats.InferredNodes)
	params["parse_repairs"] = intPtr(doc.Coverage.Stats.ParseRepairs)

	if isObservedCoverage(doc.Coverage.TextRuns) {
		runs := 0
		for _, c := range doc.Components {
			runs += len(c.TextRuns)
		}
		params["text_runs_count"] = intPtr(runs)
	}
	if isObservedCoverage(doc.Coverage.Links) {
		links := 0
		for _, rel := range doc.Relationships {
			if rel.Kind == "resource_ref" && rel.Attr == "href" {
				links++
			}
		}
		params["links_count"] = intPtr(links)
	}
	if isObservedCoverage(doc.Coverage.Controls) {
		params["controls_count"] = intPtr(len(doc.Controls))
	}
	if isObservedCoverage(doc.Coverage.Frames) {
		params["frames_count"] = intPtr(len(doc.Frames))
	}
	if isObservedCoverage(doc.Coverage.Scripts) {
		params["scripts_count"] = intPtr(len(doc.Scripts))
	}
	if isObservedCoverage(doc.Coverage.ScriptSyntax) {
		hits := 0
		for _, sc := range doc.Scripts {
			if sc.StaticSyntax != nil {
				hits += len(sc.StaticSyntax.Imports) + len(sc.StaticSyntax.LiteralURLs) + len(sc.StaticSyntax.CallNames)
			}
		}
		params["script_syntax_hits"] = intPtr(hits)
	}
	if doc.Extractor.Modules.Tables {
		params["tables_count"] = intPtr(len(doc.Tables))
	}
	if isObservedCoverage(doc.Coverage.Media) {
		params["media_count"] = intPtr(len(doc.Media))
	}
}

// ExtractRows lists matching modules (all projects if project == "", all modules if module == "")
// and exports deterministic FeatureRows in sorted <project>/<module> order.
func ExtractRows(project, module string) ([]FeatureRow, error) {
	if module != "" {
		if project == "" {
			return nil, errors.New("module filter requires a project")
		}
		m, err := store.Get(project, module)
		if err != nil {
			return nil, fmt.Errorf("no module %q in project %q", module, project)
		}
		return []FeatureRow{ExtractModule(m)}, nil
	}
	mods, err := store.List(project)
	if err != nil {
		return nil, err
	}
	rows := make([]FeatureRow, 0, len(mods))
	for _, m := range mods {
		rows = append(rows, ExtractModule(m))
	}
	return rows, nil
}

// MarshalJSONL serializes a slice of FeatureRows as compact JSONL bytes.
func MarshalJSONL(rows []FeatureRow) ([]byte, error) {
	var buf bytes.Buffer
	for _, r := range rows {
		line, err := r.MarshalCompact()
		if err != nil {
			return nil, err
		}
		buf.Write(line)
	}
	return buf.Bytes(), nil
}
