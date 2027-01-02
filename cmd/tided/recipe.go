package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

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
	if origin != "manual" && (origin != "escalated_retry" || standsIn(st.Recipe)) {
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

// couldNotRun reports whether a fetch ended before it began, because its driver cannot run on this
// machine. That says nothing about the source.
func couldNotRun(reason string) bool {
	return reason == fetch.ReasonNoBrowser || reason == fetch.ReasonDriverMissing
}

// standsIn reports whether a recipe names the driver that read the page while the one before it
// could not run. It is a record of that fetch and no reason to start with the same driver again.
func standsIn(r *store.FetchRecipe) bool {
	return couldNotRun(r.EscalatedFrom[strings.LastIndex(r.EscalatedFrom, ":")+1:])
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

// detectEscalationReason inspects a fetch result against the module's success criteria and the
// worker's structural signals (docs/design/typed-fetch-results.md §3.4). Returns ("", false, false)
// when the fetch satisfies them.
func detectEscalationReason(m store.Module, effectiveDriver string, resp fetch.WorkerResponse) (reason string, hardFailure bool, needEscalate bool) {
	if resp.NotModified {
		return "", false, false
	}
	contentBytes := indexContentBytes(resp)
	if m.MinContentBytes > 0 && contentBytes < m.MinContentBytes {
		return fetch.ReasonBelowMinBytes, true, true
	}
	if effectiveDriver != "http" {
		return "", false, false
	}
	if m.Shape != "page" && m.Shape != "components" && m.Shape != "links" {
		return "", false, false
	}
	if resp.Outcome == fetch.OutcomeIncomplete && (resp.Reason == fetch.ReasonThinShell || resp.Reason == fetch.ReasonEmptyBody) {
		return resp.Reason, false, true
	}
	// A worker that reports no outcome is still caught when it returns bytes and no content.
	if resp.Outcome == "" && contentBytes == 0 && resp.RawBytes > 0 {
		return fetch.ReasonEmptyBody, false, true
	}
	return "", false, false
}

// originRenderChecked marks a recipe whose plain fetch looked like a script shell and whose
// rendered page read the same: the page is short, and later fetches of the same size start no
// browser for it.
const originRenderChecked = "render_checked"

// overCeiling reports whether a response is larger than the keeper's byte ceiling.
func overCeiling(resp fetch.WorkerResponse, maxBytes int) bool {
	if maxBytes <= 0 {
		return false
	}
	if resp.RawBytes > maxBytes {
		return true
	}
	for _, f := range resp.Files {
		// A text that came in an older encoding has more bytes in UTF-8 than were received, and never
		// more letters.
		if len(f.Content) > maxBytes && utf8.RuneCount(f.Content) > maxBytes {
			return true
		}
	}
	return false
}

// overCeilingError is the keeper's own byte-ceiling refusal. It is typed, so no caller reads it
// as a failure another driver could change.
func overCeilingError(source string, maxBytes int) error {
	return &fetch.FetchError{
		Class:  fetch.OutcomeFailedConfig,
		Reason: fetch.ReasonTooLarge,
		Err:    fmt.Errorf("%s: body exceeds bytes_per_fetch limit (%d bytes)", source, maxBytes),
	}
}

// renderAlreadyChecked reports whether a browser read this page before and found the text the
// plain fetch returns now.
func renderAlreadyChecked(st store.State, driver string, resp fetch.WorkerResponse) bool {
	r := st.Recipe
	return r != nil && r.Criteria.Origin == originRenderChecked && r.Driver == driver &&
		resp.Reason == fetch.ReasonThinShell && r.Criteria.ContentBytes == indexContentBytes(resp)
}

// shouldEscalateFetchError decides from the typed failure whether the next fallback driver is
// tried. A different driver cannot change a missing resource, a refusal the source or the operator
// stated, a wait the source asked for, or a local limit, so those end the attempt.
func shouldEscalateFetchError(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	class, reason, _, _ := fetch.ClassifyError(err)
	switch reason {
	case fetch.ReasonNotFound, fetch.ReasonGone,
		fetch.ReasonRobotsDisallow, fetch.ReasonRobotsUnreach, fetch.ReasonCrawlDelay,
		fetch.ReasonBlockedHost, fetch.ReasonRedirectRefused, fetch.ReasonTooLarge,
		fetch.ReasonInvalidRequest, fetch.ReasonAuthRequired, fetch.ReasonLegalBlock,
		fetch.ReasonRateLimited, fetch.ReasonTooEarly:
		return "", false
	case fetch.ReasonForbidden, fetch.ReasonNoBrowser, fetch.ReasonDriverMissing:
		return reason, true
	}
	if class == fetch.OutcomeFailedRetryable {
		return reason, true
	}
	return "", false
}

// escalationCandidates lists the drivers that may take the place of the one that was tried: the
// module's fallback drivers, and in front of them its own when a learned or pinned one was tried.
// When that one could not run, the page has not changed since the module's own driver was passed
// over for it, so the own driver comes last and the page is asked for once.
func escalationCandidates(m store.Module, triedDriver, reason string, fromSticky bool) []string {
	drivers := m.FallbackDrivers
	if own := configuredDriver(m); fromSticky && couldNotRun(reason) {
		drivers = append(slices.Clone(drivers), own)
	} else if fromSticky {
		drivers = append([]string{own}, drivers...)
	}
	seen := map[string]bool{triedDriver: true}
	var cands []string
	for _, d := range drivers {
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
	if drv == ownBrowserDriver {
		return "" // it holds a page until it settles, and a wait it is given is the most it waits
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
	// Each attempt runs in its own process, so the gap between them is kept here: the default
	// host interval, or the Crawl-delay an attempt reported when that is longer.
	lastAttempt := time.Now()
	gap := fetch.DefaultMinInterval
	widen := func(r fetch.WorkerResponse) {
		if d := time.Duration(r.CrawlDelayMS) * time.Millisecond; d > gap {
			gap = d
		}
	}
	widen(resp)
	if err == nil && !resp.NotModified && overCeiling(resp, maxBytes) {
		err = overCeilingError(m.Source, maxBytes)
	}

	var reason string
	var hardFail, needEscalate, renderChecked bool
	if err != nil {
		reason, needEscalate = shouldEscalateFetchError(err)
	} else {
		reason, hardFail, needEscalate = detectEscalationReason(m, primaryDriver, resp)
		if needEscalate && !hardFail && renderAlreadyChecked(st, primaryDriver, resp) {
			needEscalate, renderChecked = false, true
		}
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
		if renderChecked {
			origin = originRenderChecked
		}
		return resp, buildRecipeForAttempt(eff, resp, origin, escalatedFrom, st.Recipe), nil
	}

	// After a failure the source or the network answered with, a fallback has to show that it was
	// served the page: its result needs a 2xx status of its own, and a driver that reports no
	// status is not started. A primary driver that could not run, or that read no page because its
	// browser broke down or was led to an address that brought none, has no answer of the source to
	// go by, so any fallback may take its place.
	needStatus := err != nil && !couldNotRun(reason) && reason != fetch.ReasonRenderFailed
	sameRender := false

	cands := escalationCandidates(m, primaryDriver, reason, fromSticky)
	for _, cand := range cands {
		if needStatus && statusBlindDriver(cand) {
			continue
		}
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
		if wait := gap - autoSince(lastAttempt); wait > 0 {
			if autoSleep(ctx, wait) != nil {
				break
			}
		}
		candResp, retryErr := retryFn(ctx, candReq)
		lastAttempt = time.Now()
		widen(candResp)
		if retryErr != nil {
			continue
		}
		if overCeiling(candResp, maxBytes) {
			continue
		}
		if needStatus && (candResp.Status < 200 || candResp.Status > 299) {
			continue
		}
		if _, candHardFail, candNeedsEsc := detectEscalationReason(m, cand, candResp); candHardFail || candNeedsEsc {
			continue
		}
		// A fallback has to yield content, and after a thin shell more content than the shell.
		if indexContentBytes(candResp) == 0 {
			continue
		}
		if err == nil && reason == fetch.ReasonThinShell {
			if plainIsComplete(resp, typedResponse(candResp, nil), nil, m.Shape) {
				// The browser read the same page: it is short, not unrendered.
				sameRender = true
				continue
			}
			if !carriesMore(resp, candResp, m.Shape) {
				continue
			}
		}
		if fromSticky && couldNotRun(reason) {
			return candResp, nil, nil // the driver that was learned or pinned keeps its place
		}
		return candResp, buildRecipeForAttempt(candMod, candResp, "escalated_retry", primaryDriver+":"+reason, nil), nil
	}

	// No fallback driver succeeded.
	if err != nil {
		return resp, nil, err
	}
	if hardFail {
		return resp, nil, fmt.Errorf("%s: fetched %d bytes below min_content_bytes (%d) and no fallback driver succeeded", m.Source, indexContentBytes(resp), m.MinContentBytes)
	}
	// A thin page with no fallback that added to it: keep the primary response. When a browser
	// read the same text, remember that, so the next fetch of this page starts none.
	origin := "configured"
	if fromSticky && st.Recipe != nil {
		origin = st.Recipe.Criteria.Origin
	}
	if sameRender {
		origin = originRenderChecked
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
