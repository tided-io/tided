package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/store"
)

func configuredDriver(m store.Module) string {
	if s := strings.TrimSpace(m.Driver); s != "" {
		return s
	}
	if m.Render {
		return "chrome"
	}
	return "http"
}

// effectiveModuleForFetch applies any sticky learned or manually pinned FetchRecipe from state
// on top of the manifest's module defaults without ever mutating tided.toml.
func effectiveModuleForFetch(m store.Module, st store.State) (store.Module, bool) {
	if st.Recipe == nil || strings.TrimSpace(st.Recipe.Driver) == "" {
		return m, false
	}
	origin := strings.TrimSpace(st.Recipe.Criteria.Origin)
	if origin != "escalated_retry" && origin != "manual" {
		return m, false
	}
	eff := m
	eff.Driver = st.Recipe.Driver
	eff.Render = st.Recipe.Render || strings.EqualFold(st.Recipe.Driver, "chrome")
	if st.Recipe.RenderWait != "" {
		eff.RenderWait = st.Recipe.RenderWait
	}
	if st.Recipe.WaitSelector != "" {
		eff.WaitSelector = st.Recipe.WaitSelector
	}
	return eff, true
}

func indexContentBytes(resp fetch.WorkerResponse) int {
	for _, f := range resp.Files {
		if f.Path == store.Path {
			return len(f.Content)
		}
	}
	total := 0
	for _, f := range resp.Files {
		total += len(f.Content)
	}
	return total
}

func indexContentLower(resp fetch.WorkerResponse) string {
	for _, f := range resp.Files {
		if f.Path == store.Path {
			b := f.Content
			if len(b) > 4096 {
				b = b[:4096]
			}
			return strings.ToLower(string(b))
		}
	}
	return ""
}

// detectEscalationReason inspects a fetch result against the module's success criteria and
// thin-SPA shell heuristics. Returns ("", false) when the fetch satisfies success criteria.
func detectEscalationReason(m store.Module, effectiveDriver string, resp fetch.WorkerResponse) (reason string, hardFailure bool, needEscalate bool) {
	if resp.NotModified {
		return "", false, false
	}
	contentBytes := indexContentBytes(resp)
	if m.MinContentBytes > 0 && contentBytes < m.MinContentBytes {
		return "below_min_bytes", true, true
	}
	if effectiveDriver != "http" {
		return "", false, false
	}
	if m.Shape != "page" && m.Shape != "components" && m.Shape != "links" {
		return "", false, false
	}
	if contentBytes == 0 && resp.RawBytes > 0 {
		return "empty_body", false, true
	}
	sample := indexContentLower(resp)
	jsMarkers := []string{
		"enable javascript",
		"javascript is required",
		"javascript must be enabled",
		"requires javascript",
		"loading...",
		"__next_data__",
		`id="root"`,
		`id="app"`,
		`id="__next"`,
	}
	if contentBytes < 240 && resp.RawBytes >= 256 {
		for _, marker := range jsMarkers {
			if strings.Contains(sample, marker) {
				return "thin_spa_shell", false, true
			}
		}
	}
	return "", false, false
}

func shouldEscalateFetchError(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	low := strings.ToLower(err.Error())
	// Never escalate dead pages (handled by 404 relocation), policy/robots blocks, SSRF, or local config errors.
	for _, stop := range []string{
		"http 404", "http 410", "status 404", "status 410",
		"robots.txt", "blocked host", "refusing cleartext",
		"headers_env", "exceeds bytes_per_fetch", "private address",
	} {
		if strings.Contains(low, stop) {
			return "", false
		}
	}
	switch {
	case strings.Contains(low, "http 403") || strings.Contains(low, "status 403"):
		return "http_403", true
	case strings.Contains(low, "http 429") || strings.Contains(low, "status 429"):
		return "http_429", true
	case strings.Contains(low, "http 5") || strings.Contains(low, "status 5"):
		return "http_5xx", true
	case strings.Contains(low, "not installed") || strings.Contains(low, "no browser"):
		return "driver_unavailable", true
	default:
		return "fetch_error", true
	}
}

func escalationCandidates(m store.Module, triedDriver string, fromSticky bool) []string {
	seen := map[string]bool{triedDriver: true}
	var cands []string
	if fromSticky {
		base := configuredDriver(m)
		if !seen[base] {
			seen[base] = true
			cands = append(cands, base)
		}
	}
	for _, d := range m.FallbackDrivers {
		d = strings.TrimSpace(d)
		if d != "" && !seen[d] {
			seen[d] = true
			cands = append(cands, d)
		}
	}
	return cands
}

func fallbackWaitForDriver(m store.Module, drv string) string {
	if drv == "http" {
		return ""
	}
	if strings.TrimSpace(m.FallbackRenderWait) != "" {
		return strings.TrimSpace(m.FallbackRenderWait)
	}
	if strings.TrimSpace(m.RenderWait) != "" {
		return strings.TrimSpace(m.RenderWait)
	}
	return "2s"
}

func buildRecipeForAttempt(eff store.Module, resp fetch.WorkerResponse, origin, escalatedFrom string, prev *store.FetchRecipe) *store.FetchRecipe {
	drv := configuredDriver(eff)
	reqJS := drv != "http"
	if prev != nil && prev.Driver == drv && prev.RequiresJS {
		reqJS = true
	}
	return &store.FetchRecipe{
		Driver:        drv,
		Render:        eff.Render || drv == "chrome",
		RenderWait:    eff.RenderWait,
		WaitSelector:  eff.WaitSelector,
		RequiresJS:    reqJS,
		EscalatedFrom: escalatedFrom,
		Criteria: store.FetchSuccessCriteria{
			HTTPStatus:   200,
			ContentBytes: indexContentBytes(resp),
			MinBytes:     eff.MinContentBytes,
			WaitSelector: eff.WaitSelector,
			VerifiedAt:   time.Now().UTC(),
			Origin:       origin,
		},
	}
}

// runFetchWithRecipeEscalation runs the module's effective fetch (honoring any sticky learned
// recipe first) and, when configured with fallback_drivers (or when a sticky recipe breaks),
// retries along the escalation ladder and returns the winning FetchRecipe to persist.
func runFetchWithRecipeEscalation(
	ctx context.Context,
	m store.Module,
	st store.State,
	maxBytes int,
	primaryFn func(ctx context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error),
	retryFn func(ctx context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error),
) (fetch.WorkerResponse, *store.FetchRecipe, error) {
	eff, fromSticky := effectiveModuleForFetch(m, st)
	primaryDriver := configuredDriver(eff)

	wreq, rerr := resolveModuleWorkerReq(m, maxBytes, st)
	if rerr != nil {
		return fetch.WorkerResponse{}, nil, rerr
	}

	resp, err := primaryFn(ctx, wreq)
	if err == nil && !resp.NotModified && maxBytes > 0 {
		if resp.RawBytes > maxBytes {
			err = fmt.Errorf("%s: body exceeds bytes_per_fetch limit (%d bytes)", m.Source, maxBytes)
		} else {
			for _, f := range resp.Files {
				if len(f.Content) > maxBytes {
					err = fmt.Errorf("%s: body exceeds bytes_per_fetch limit (%d bytes)", m.Source, maxBytes)
					break
				}
			}
		}
	}

	var reason string
	var hardFail, needEscalate bool
	if err != nil {
		reason, needEscalate = shouldEscalateFetchError(err)
	} else {
		reason, hardFail, needEscalate = detectEscalationReason(m, primaryDriver, resp)
	}

	if !needEscalate {
		if err != nil {
			return resp, nil, err
		}
		origin := "configured"
		escalatedFrom := ""
		if fromSticky && st.Recipe != nil {
			origin = st.Recipe.Criteria.Origin
			escalatedFrom = st.Recipe.EscalatedFrom
		}
		return resp, buildRecipeForAttempt(eff, resp, origin, escalatedFrom, st.Recipe), nil
	}

	cands := escalationCandidates(m, primaryDriver, fromSticky)
	for _, cand := range cands {
		candMod := m
		candMod.Driver = cand
		candMod.Render = cand == "chrome"
		candMod.RenderWait = fallbackWaitForDriver(m, cand)
		candMod.WaitSelector = m.WaitSelector

		// Escalation retries always perform a fresh non-conditional fetch (no ETag/Last-Modified
		// from the failed/thin primary driver).
		candReq, cerr := resolveModuleWorkerReq(candMod, maxBytes, store.State{})
		if cerr != nil {
			continue
		}
		candResp, retryErr := retryFn(ctx, candReq)
		if retryErr != nil {
			continue
		}
		if maxBytes > 0 {
			if candResp.RawBytes > maxBytes {
				continue
			}
			tooBig := false
			for _, f := range candResp.Files {
				if len(f.Content) > maxBytes {
					tooBig = true
					break
				}
			}
			if tooBig {
				continue
			}
		}
		if _, candHardFail, candNeedsEsc := detectEscalationReason(m, cand, candResp); candHardFail || candNeedsEsc {
			continue
		}
		// Require a JS escalation to yield non-empty content (and when triggered by a thin shell,
		// strictly more content than the primary thin shell).
		if indexContentBytes(candResp) == 0 {
			continue
		}
		if err == nil && indexContentBytes(candResp) <= indexContentBytes(resp) && reason == "thin_spa_shell" {
			continue
		}
		recipe := buildRecipeForAttempt(candMod, candResp, "escalated_retry", primaryDriver+":"+reason, nil)
		return candResp, recipe, nil
	}

	// No fallback driver succeeded.
	if err != nil {
		return resp, nil, err
	}
	if hardFail {
		return resp, nil, fmt.Errorf("%s: fetched %d bytes below min_content_bytes (%d) and no fallback driver succeeded", m.Source, indexContentBytes(resp), m.MinContentBytes)
	}
	// Heuristic-only thin-SPA warning with no working fallback: keep primary response cleanly.
	origin := "configured"
	if fromSticky && st.Recipe != nil {
		origin = st.Recipe.Criteria.Origin
	}
	return resp, buildRecipeForAttempt(eff, resp, origin, "", st.Recipe), nil
}

func formatRecipeBrief(r *store.FetchRecipe) string {
	if r == nil || r.Driver == "" {
		return ""
	}
	if r.Driver == "http" && r.EscalatedFrom == "" && r.Criteria.Origin != "manual" && !r.RequiresJS {
		return ""
	}
	parts := []string{r.Driver}
	if r.RenderWait != "" {
		parts = append(parts, "wait="+r.RenderWait)
	}
	if r.RequiresJS {
		parts = append(parts, "js")
	}
	if r.WaitSelector != "" {
		parts = append(parts, "sel="+r.WaitSelector)
	}
	return strings.Join(parts, ",")
}

type recipeEntry struct {
	Project         string             `json:"project"`
	Module          string             `json:"module"`
	Configured      string             `json:"configured_driver"`
	FallbackDrivers []string           `json:"fallback_drivers,omitempty"`
	MinContentBytes int                `json:"min_content_bytes,omitempty"`
	Recipe          *store.FetchRecipe `json:"recipe,omitempty"`
}

func recipeCommand(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: tided recipe <show|set|reset> ...")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "show":
		fs := flag.NewFlagSet("recipe show", flag.ContinueOnError)
		project := fs.String("project", projectDefault(), "project name")
		asJSON := fs.Bool("json", false, "output JSON")
		var modArg string
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			modArg, rest = rest[0], rest[1:]
		}
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if modArg == "" && fs.NArg() > 0 {
			modArg = fs.Arg(0)
		}
		mods, err := store.List(*project)
		if err != nil {
			return err
		}
		var entries []recipeEntry
		for _, m := range mods {
			if modArg != "" && m.Name != modArg {
				continue
			}
			st := store.GetState(m.Project, m.Name)
			entries = append(entries, recipeEntry{
				Project:         m.Project,
				Module:          m.Name,
				Configured:      configuredDriver(m),
				FallbackDrivers: m.FallbackDrivers,
				MinContentBytes: m.MinContentBytes,
				Recipe:          st.Recipe,
			})
		}
		if modArg != "" && len(entries) == 0 {
			return fmt.Errorf("no module %q in project %q", modArg, *project)
		}
		if *asJSON {
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			enc.SetIndent("", "  ")
			if err := enc.Encode(entries); err != nil {
				return err
			}
			_, err = stdout.Write(buf.Bytes())
			return err
		}
		w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "MODULE\tCONFIGURED\tACTIVE RECIPE\tWAIT\tJS\tESCALATED FROM\tOK RUNS\tORIGIN")
		for _, e := range entries {
			drv, wait, js, esc, okRuns, origin := "-", "-", "false", "-", "0", "-"
			if e.Recipe != nil {
				drv = e.Recipe.Driver
				if e.Recipe.RenderWait != "" {
					wait = e.Recipe.RenderWait
				}
				if e.Recipe.RequiresJS {
					js = "true"
				}
				if e.Recipe.EscalatedFrom != "" {
					esc = e.Recipe.EscalatedFrom
				}
				okRuns = fmt.Sprintf("%d", e.Recipe.Criteria.ConsecutiveOK)
				if e.Recipe.Criteria.Origin != "" {
					origin = e.Recipe.Criteria.Origin
				}
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.Module, e.Configured, drv, wait, js, esc, okRuns, origin)
		}
		return w.Flush()

	case "set":
		fs := flag.NewFlagSet("recipe set", flag.ContinueOnError)
		project := fs.String("project", projectDefault(), "project name")
		driver := fs.String("driver", "", "driver to pin (http, chrome, cdp, playwright, or external slug)")
		renderWait := fs.String("render-wait", "", "JS settle wait duration (e.g. 2s)")
		waitSel := fs.String("wait-selector", "", "optional CSS selector to wait for")
		requiresJS := fs.Bool("requires-js", false, "mark that this page requires JS rendering")
		var modName string
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			modName, rest = rest[0], rest[1:]
		}
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if modName == "" && fs.NArg() > 0 {
			modName = fs.Arg(0)
		}
		if modName == "" || strings.TrimSpace(*driver) == "" {
			return errors.New("usage: tided recipe set <module> -driver <name> [-render-wait 2s] [-wait-selector CSS] [-requires-js]")
		}
		m, err := store.Get(*project, modName)
		if err != nil {
			return fmt.Errorf("no module %q in project %q", modName, *project)
		}
		drv := strings.TrimSpace(*driver)
		if err := fetch.ValidateDriver(drv); err != nil {
			return err
		}
		if _, err := fetch.ValidateRenderWait(*renderWait); err != nil {
			return err
		}
		reqJS := *requiresJS || drv != "http"
		r := store.FetchRecipe{
			Driver:       drv,
			Render:       drv == "chrome",
			RenderWait:   strings.TrimSpace(*renderWait),
			WaitSelector: strings.TrimSpace(*waitSel),
			RequiresJS:   reqJS,
			Criteria: store.FetchSuccessCriteria{
				MinBytes:     m.MinContentBytes,
				WaitSelector: strings.TrimSpace(*waitSel),
				VerifiedAt:   time.Now().UTC(),
				Origin:       "manual",
			},
		}
		if err := store.RecordRecipe(*project, modName, r); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "pinned recipe for %s/%s: driver=%s render_wait=%q requires_js=%v\n", *project, modName, r.Driver, r.RenderWait, r.RequiresJS)
		return nil

	case "reset":
		fs := flag.NewFlagSet("recipe reset", flag.ContinueOnError)
		project := fs.String("project", projectDefault(), "project name")
		var modName string
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			modName, rest = rest[0], rest[1:]
		}
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if modName == "" && fs.NArg() > 0 {
			modName = fs.Arg(0)
		}
		if modName == "" {
			return errors.New("usage: tided recipe reset <module> [-project P]")
		}
		if _, err := store.Get(*project, modName); err != nil {
			return fmt.Errorf("no module %q in project %q", modName, *project)
		}
		if err := store.ResetRecipe(*project, modName); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "reset recipe for %s/%s\n", *project, modName)
		return nil

	default:
		return fmt.Errorf("unknown recipe subcommand %q (want show, set, or reset)", sub)
	}
}
