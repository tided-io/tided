package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	policygate "github.com/tided-io/tided/examples/policy-gate"
	"github.com/tided-io/tided/internal/discover"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/policy"
	"github.com/tided-io/tided/internal/store"
)

// fetchResult is what `tided fetch <url> -json` prints: the worker response, the driver that
// produced it, the one next step and, under -auto, every hop taken
// (docs/design/typed-fetch-results.md §3.5, §3.6).
type fetchResult struct {
	fetch.WorkerResponse
	Driver      string           `json:"driver"`
	Next        string           `json:"next"`
	NextCommand string           `json:"next_command,omitempty"`
	Hops        []fetchHop       `json:"hops,omitempty"`
	Candidates  []fetchCandidate `json:"candidates,omitempty"`
}

// fetchHop records one step of an -auto run.
type fetchHop struct {
	Step          string `json:"step"` // fetch | decide | probe
	Driver        string `json:"driver,omitempty"`
	Outcome       string `json:"outcome,omitempty"`
	Reason        string `json:"reason,omitempty"`
	Status        int    `json:"status,omitempty"`
	ContentBytes  *int   `json:"content_bytes,omitempty"`
	By            string `json:"by,omitempty"`
	Action        string `json:"action,omitempty"`
	Missing       string `json:"missing,omitempty"`
	RobotsOutcome string `json:"robots_outcome,omitempty"`
	FeedCount     *int   `json:"feed_count,omitempty"`
	SitemapCount  *int   `json:"sitemap_count,omitempty"`
	Note          string `json:"note,omitempty"`
	ElapsedMS     int64  `json:"elapsed_ms"`
}

// fetchCandidate is a feed or sitemap the probe found for the page.
type fetchCandidate struct {
	URL              string `json:"url"`
	Kind             string `json:"kind"`
	RecommendedShape string `json:"recommended_shape,omitempty"`
}

const maxFetchCandidates = 5

// externalBrowserDrivers are the external driver slugs -auto treats as browsers.
var externalBrowserDrivers = []string{"cdp", "playwright", "browser"}

// ownBrowserDriver is TIDED's own browser driver. When it is installed -auto starts it before
// the built-in one: it reports the status and the address of the page it loaded, and the built-in
// driver reports neither.
const ownBrowserDriver = "browser"

// availableBrowserDrivers lists the browser drivers installed on this machine in the order -auto
// tries them: TIDED's own driver, the built-in "chrome" when a browser is found, then each other
// installed external driver. Tests may substitute it.
var availableBrowserDrivers = func() []string {
	installed := func(slug string) bool {
		_, err := fetch.ResolveExternalDriver(slug)
		return err == nil
	}
	var out []string
	if installed(ownBrowserDriver) {
		out = append(out, ownBrowserDriver)
	}
	if _, err := fetch.FindBrowser(""); err == nil {
		out = append(out, "chrome")
	}
	for _, slug := range externalBrowserDrivers {
		if slug != ownBrowserDriver && installed(slug) {
			out = append(out, slug)
		}
	}
	return out
}

// waitsForElement reports whether a driver can hold a page until an element appears. The built-in
// driver holds one for a time, whatever is on it.
func waitsForElement(slug string) bool { return slug != "chrome" }

// setAside says why a browser driver made no browser fetch, so that the next one is started. The
// driver turned the request down without asking the site for anything (it cannot start, or it does
// not serve what was asked), or it broke off without an answer. A status shows that it asked. A
// driver that broke off may have asked too, and no second browser asks a site that refused the
// plain fetch: there it has made the fetch.
func setAside(plain, resp fetch.WorkerResponse, err error) string {
	switch {
	case errors.Is(err, fetch.ErrNoAnswer) && plain.Reason != fetch.ReasonForbidden:
		return "set aside, it gave no answer: " + inOneLine(resp.Error)
	case resp.Outcome == fetch.OutcomeFailedConfig && resp.Status == 0 &&
		(resp.Reason == fetch.ReasonInvalidRequest || resp.Reason == fetch.ReasonDriverMissing || resp.Reason == fetch.ReasonNoBrowser):
		return "set aside, the page was not fetched: " + inOneLine(resp.Error)
	}
	return ""
}

// maxQuoted is the most a hop quotes of another program's words, in letters.
const maxQuoted = 240

// inOneLine quotes another program's words in a hop. Such words can hold line ends, codes a
// terminal obeys, or a whole page, and a hop is one line of the keeper's own.
func inOneLine(words string) string {
	fields := strings.FieldsFunc(words, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
	line := []rune(strings.Join(fields, " "))
	if len(line) > maxQuoted {
		return string(line[:maxQuoted]) + "…"
	}
	return string(line)
}

// statusBlindDriver reports whether a driver returns a rendered document without the HTTP status
// of the page it loaded. The built-in driver reads the document and nothing else, so an error page
// and the page itself look the same to it.
func statusBlindDriver(slug string) bool { return slug == "chrome" }

func failedOutcome(outcome string) bool {
	return outcome == fetch.OutcomeFailedRetryable || outcome == fetch.OutcomeFailedPermanent || outcome == fetch.OutcomeFailedConfig
}

// browserDriversFor lists the installed browser drivers worth starting after resp. A shape that
// is not a rendered document has none, and TIDED's own driver reads a page as text or not at all.
// After a failed fetch only a driver that reports the HTTP status of the page it loaded can show
// that the browser was served the page, so a driver that reports none is left out. When the caller
// named an element to wait for, a driver that cannot wait for one is left out as well.
func browserDriversFor(resp fetch.WorkerResponse, shape, waitSelector string) []string {
	if !fetch.PageLikeShape(shape) {
		return nil
	}
	var out []string
	for _, d := range availableBrowserDrivers() {
		if failedOutcome(resp.Outcome) && statusBlindDriver(d) {
			continue
		}
		if waitSelector != "" && !waitsForElement(d) {
			continue
		}
		if d == ownBrowserDriver && !readAsText(shape) {
			continue
		}
		out = append(out, d)
	}
	return out
}

// browserResultReplaces reports whether a browser fetch replaces the earlier result of the same
// page. It has to be a fetched page with content. After a failed fetch it also has to carry a
// 2xx status of its own; after an incomplete one it has to carry more content. note says why a
// fetched page was set aside.
func browserResultReplaces(prev, next fetch.WorkerResponse, nextErr error, shape string) (replaces bool, note string) {
	if nextErr != nil || next.Outcome != fetch.OutcomeFetched || indexContentBytes(next) == 0 {
		return false, ""
	}
	if failedOutcome(prev.Outcome) {
		if next.Status < 200 || next.Status > 299 {
			return false, "set aside: after a failed fetch a browser result needs a 2xx status of its own"
		}
		return true, ""
	}
	return carriesMore(prev, next, shape), ""
}

// readAsText reports whether a shape keeps a page as its text. Two drivers lay the same text out
// differently (one writes a heading as "# Title", another as "Title" over a blank line), so two
// readings of it are compared by their words. What the other shapes keep is data.
func readAsText(shape string) bool { return shape == "" || shape == "page" }

// carriesMore reports whether next holds more of a page than prev: more words of its text, for
// the longer layout of a page is not more of it. Data, and text without a word, is measured in
// bytes.
func carriesMore(prev, next fetch.WorkerResponse, shape string) bool {
	if readAsText(shape) {
		if was, now := contentWords(prev), contentWords(next); was > 0 || now > 0 {
			return now > was
		}
	}
	return indexContentBytes(next) > indexContentBytes(prev)
}

// contentWords counts the words in the content indexContentBytes measures.
func contentWords(resp fetch.WorkerResponse) int {
	if c, ok := indexContent(resp); ok {
		return countWords(c)
	}
	total := 0
	for _, f := range resp.Files {
		total += countWords(f.Content)
	}
	return total
}

// indexContent returns the response's page content, and whether it has any file for it.
func indexContent(resp fetch.WorkerResponse) ([]byte, bool) {
	for _, f := range resp.Files {
		if f.Path == store.Path {
			return f.Content, true
		}
	}
	return nil, false
}

// plainIsComplete reports whether a browser fetch read the page the plain fetch before it did: the
// page is short, not unrendered. That is the same content, or for a page's text the same words in
// the same order. A browser that read less than the plain text shows no such thing: what is gone
// can be the note that the page is loading.
func plainIsComplete(plain, rendered fetch.WorkerResponse, renderedErr error, shape string) bool {
	if renderedErr != nil || rendered.Outcome != fetch.OutcomeFetched {
		return false
	}
	a, okA := indexContent(plain)
	b, okB := indexContent(rendered)
	a, b = bytes.TrimSpace(a), bytes.TrimSpace(b)
	if !okA || !okB || len(a) == 0 {
		return false
	}
	return bytes.Equal(a, b) || readAsText(shape) && sameWords(a, b)
}

// sameWords reports whether two texts are the same words in the same order. Texts without a word
// have nothing to compare.
func sameWords(a, b []byte) bool {
	next, stop := iter.Pull(pageWords(b))
	defer stop()
	some := false
	for word := range pageWords(a) {
		if other, ok := next(); !ok || !bytes.Equal(word, other) {
			return false
		}
		some = true
	}
	_, more := next()
	return some && !more
}

// unspaced are the scripts written without spaces between words.
var unspaced = []*unicode.RangeTable{
	unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar,
}

// pageWords yields the words of a page's text: its runs of letters and digits, with the marks on
// them. In a script written without spaces between words each letter counts as one.
func pageWords(text []byte) iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		start, single := -1, false // where the word being read starts, and whether it is one letter
		for at := 0; at < len(text); {
			r, size := utf8.DecodeRune(text[at:])
			letter := unicode.IsLetter(r) || unicode.IsDigit(r)
			alone := letter && unicode.In(r, unspaced...)
			if start >= 0 && (alone || letter && single || !letter && !unicode.IsMark(r)) {
				if !yield(text[start:at]) {
					return
				}
				start = -1
			}
			if letter && start < 0 {
				start, single = at, alone
			}
			at += size
		}
		if start >= 0 {
			yield(text[start:])
		}
	}
}

func countWords(text []byte) int {
	n := 0
	for range pageWords(text) {
		n++
	}
	return n
}

// emptyNonPage reports an empty result for a shape no browser or feed leads to more of.
func emptyNonPage(resp fetch.WorkerResponse, shape string) bool {
	return resp.Outcome == fetch.OutcomeIncomplete && resp.Reason == fetch.ReasonEmptyBody && !fetch.PageLikeShape(shape)
}

func driverLabel(req fetch.WorkerRequest) string {
	d := strings.TrimSpace(req.Driver)
	if d == "" {
		if req.Render {
			return "chrome"
		}
		return "http"
	}
	return d
}

// typedResponse returns the response as typed data whether the fetch succeeded or failed. A
// runner that reports no outcome (an older driver) is read from what it returned.
func typedResponse(resp fetch.WorkerResponse, err error) fetch.WorkerResponse {
	if err != nil {
		class, reason, status, retryAfter := fetch.ClassifyError(err)
		return fetch.WorkerResponse{
			Error:        err.Error(),
			Outcome:      class,
			Reason:       reason,
			Status:       status,
			RetryAfterS:  retryAfter,
			FinalURL:     resp.FinalURL,
			RobotsPolicy: resp.RobotsPolicy,
			CrawlDelayMS: resp.CrawlDelayMS,
		}
	}
	if resp.Outcome == "" {
		switch {
		case resp.NotModified:
			resp.Outcome = fetch.OutcomeUnchanged
		case indexContentBytes(resp) == 0:
			resp.Outcome, resp.Reason = fetch.OutcomeIncomplete, fetch.ReasonEmptyBody
		default:
			resp.Outcome = fetch.OutcomeFetched
		}
	}
	return resp
}

// robotsOutcomeFromReason maps a robots failure reason onto the probe's robots_outcome vocabulary,
// so the policy sees what the fetch already learned.
func robotsOutcomeFromReason(reason string) string {
	switch reason {
	case fetch.ReasonRobotsDisallow:
		return fetch.RobotsOutcomeExplicitDisallow
	case fetch.ReasonRobotsUnreach:
		return fetch.RobotsOutcomeHTTPError
	}
	return ""
}

func situationOf(resp fetch.WorkerResponse, drivers []string) policy.FetchSituation {
	return policy.FetchSituation{
		Outcome:          resp.Outcome,
		Reason:           resp.Reason,
		RobotsOutcome:    robotsOutcomeFromReason(resp.Reason),
		BrowserAvailable: len(drivers) > 0,
	}
}

func sourceContentType(resp fetch.WorkerResponse) string {
	if resp.Signals != nil {
		return resp.Signals.SourceContentType
	}
	return ""
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// nextCommand spells the next step as a tided command when one exists.
func nextCommand(next, rawURL string) string {
	q := shellQuote(rawURL)
	switch {
	case next == policy.NextRender:
		return "tided fetch " + q + " -driver chrome -json"
	case strings.HasPrefix(next, policy.NextDriverPrefix):
		return "tided fetch " + q + " -driver " + strings.TrimPrefix(next, policy.NextDriverPrefix) + " -json"
	case next == policy.NextAuto:
		return "tided fetch " + q + " -auto -json"
	case next == policy.NextDiscoverSurface:
		return "tided discover -mode surface " + q
	case next == policy.NextRelocate:
		return "tided discover -mode relocate " + q
	case next == policy.NextReaderPDF:
		return "tided fetch " + q + " -reader pdf"
	case next == policy.NextReshapeRaw:
		return "tided fetch " + q + " -shape raw -out <file>"
	}
	return ""
}

// resultForSingleFetch builds the typed result for one fetch without -auto. The next step comes
// from the Go table alone, so a plain fetch starts no extra process.
func resultForSingleFetch(req fetch.WorkerRequest, resp fetch.WorkerResponse, err error) fetchResult {
	typed := typedResponse(resp, err)
	driver := driverLabel(req)
	drivers := browserDriversFor(typed, req.Shape, req.WaitSelector)
	sit := situationOf(typed, drivers)
	if driver != "http" {
		// A browser already produced this result; another browser is not the next step.
		drivers, sit.BrowserTried = nil, true
	}
	next := policy.NextStep(policy.DecideFetchEscalation(sit), sit, sourceContentType(typed), drivers, false)
	if emptyNonPage(typed, req.Shape) {
		// An empty file is what the source holds.
		next = policy.NextStop
	}
	return fetchResult{
		WorkerResponse: typed,
		Driver:         driver,
		Next:           next,
		NextCommand:    nextCommand(next, req.Source),
	}
}

// decideFetchEscalation asks the graph when a graphula binary is installed and the Go table
// otherwise. A graph the operator named is never replaced by the table: its failure is returned.
func decideFetchEscalation(ctx context.Context, graphPath string, s policy.FetchSituation) (policy.Decision, string, error) {
	d, err := policy.GateFetchEscalation(ctx, graphPath, policygate.FetchEscalationGraph, s)
	if err == nil {
		return d, "", nil
	}
	if graphPath != "" {
		return policy.Decision{}, "", err
	}
	if errors.Is(err, policy.ErrGraphulaNotInstalled) {
		return policy.DecideFetchEscalation(s), "", nil
	}
	return policy.DecideFetchEscalation(s), "graph not evaluated: " + err.Error(), nil
}

func intRef(v int) *int { return &v }

// maxShortPause is the longest pause a run waits out by itself when a source asks for one. A longer
// one is returned to the caller.
const maxShortPause = 10 * time.Second

// shortPause is how long to wait before the one more request a source agreed to: it answered 429 or
// 503 and named a time to come back (Retry-After) that is no longer than maxShortPause. A longer
// Crawl-delay takes the place of that time, and is held to the same limit.
func shortPause(answer fetch.WorkerResponse) (time.Duration, bool) {
	if answer.Outcome != fetch.OutcomeFailedRetryable || answer.RetryAfterS <= 0 {
		return 0, false
	}
	pause := max(time.Duration(answer.RetryAfterS)*time.Second, time.Duration(answer.CrawlDelayMS)*time.Millisecond)
	return pause, pause <= maxShortPause
}

// runFetchAuto fetches over HTTP, once more when the source asked for a short pause, and, when the
// result is not clean, lets the escalation policy choose the one next step: at most one probe and
// one browser fetch, each through the existing workers, the keeper gate and per-origin pacing.
func runFetchAuto(ctx context.Context, base fetch.WorkerRequest, graphPath string) (fetchResult, error) {
	var hops []fetchHop
	// Each hop runs in its own child, so the gap between requests to the origin is kept here:
	// the default host interval, or the robots.txt Crawl-delay the last fetch reported.
	var lastNet time.Time
	gap := fetch.DefaultMinInterval
	pace := func(pause time.Duration) error {
		if lastNet.IsZero() {
			return nil
		}
		wait := max(gap, pause) - autoSince(lastNet)
		if wait <= 0 {
			return nil
		}
		return autoSleep(ctx, wait)
	}
	fetchHopFor := func(req fetch.WorkerRequest, pause time.Duration) (fetch.WorkerResponse, error) {
		if perr := pace(pause); perr != nil {
			return typedResponse(fetch.WorkerResponse{}, perr), perr
		}
		start := time.Now()
		resp, err := runFetchWorker(ctx, req)
		lastNet = time.Now()
		typed := typedResponse(resp, err)
		if d := time.Duration(typed.CrawlDelayMS) * time.Millisecond; d > gap {
			gap = d
		}
		hop := fetchHop{
			Step:      "fetch",
			Driver:    driverLabel(req),
			Outcome:   typed.Outcome,
			Reason:    typed.Reason,
			Status:    typed.Status,
			ElapsedMS: time.Since(start).Milliseconds(),
		}
		if err == nil {
			hop.ContentBytes = intRef(indexContentBytes(typed))
		}
		hops = append(hops, hop)
		return typed, err
	}

	httpReq := base
	httpReq.Driver, httpReq.Render = "", false
	final, finalErr := fetchHopFor(httpReq, 0)
	finalDriver := "http"
	if pause, short := shortPause(final); short {
		again, err := fetchHopFor(httpReq, pause)
		if ctx.Err() != nil {
			// The run ended before the second answer: the first one is the result, and no graph
			// can be asked any more.
			first := resultForSingleFetch(httpReq, final, finalErr)
			first.Hops = hops
			return first, finalErr
		}
		hops[0].Note = fmt.Sprintf("asked again after %s", pause)
		final, finalErr = again, err
	}
	plain := len(hops) - 1 // the last hop of the plain fetch
	if base.WaitSelector != "" {
		// Only a browser driver waits for an element: this stands until one makes the fetch.
		hops[plain].Note = "not waited for " + base.WaitSelector + ": no browser driver that can wait for an element made the fetch"
	}

	if final.Outcome == fetch.OutcomeFetched || final.Outcome == fetch.OutcomeUnchanged {
		// The common case ends here: one robots.txt lookup, one request, no policy process.
		return fetchResult{WorkerResponse: final, Driver: finalDriver, Next: policy.NextDone, Hops: hops}, nil
	}

	if emptyNonPage(final, base.Shape) {
		// An empty file is what the source holds: no browser and no feed leads to more of it.
		return fetchResult{WorkerResponse: final, Driver: finalDriver, Next: policy.NextStop, Hops: hops}, finalErr
	}

	drivers := browserDriversFor(final, base.Shape, base.WaitSelector)
	sit := situationOf(final, drivers)
	var candidates []fetchCandidate
	probed := false
	var decision policy.Decision

	for round := 0; round < 4; round++ {
		start := time.Now()
		d, note, err := decideFetchEscalation(ctx, graphPath, sit)
		if err != nil {
			// The operator's graph could not decide. The built-in table never stands in for a
			// graph the operator named, so its failure is the result: something to correct on
			// this machine. The hops keep what the fetch returned.
			gerr := &fetch.FetchError{Class: fetch.OutcomeFailedConfig, Reason: fetch.ReasonInvalidRequest, Err: fmt.Errorf("graph %s could not decide: %w", graphPath, err)}
			hops = append(hops, fetchHop{Step: "decide", By: policy.DecidedByGraph, Note: "graph not evaluated", ElapsedMS: time.Since(start).Milliseconds()})
			failed := typedResponse(fetch.WorkerResponse{FinalURL: final.FinalURL, RobotsPolicy: final.RobotsPolicy, CrawlDelayMS: final.CrawlDelayMS}, gerr)
			return fetchResult{WorkerResponse: failed, Driver: finalDriver, Next: policy.NextFixConfig, Hops: hops, Candidates: candidates}, gerr
		}
		decision = d
		hops = append(hops, fetchHop{
			Step: "decide", By: d.By, Action: d.Action, Missing: d.Missing, Note: note,
			ElapsedMS: time.Since(start).Milliseconds(),
		})

		if !d.Resolved() && !probed {
			probed = true
			if perr := pace(0); perr != nil {
				hops = append(hops, fetchHop{Step: "probe", Note: "probe not run: " + perr.Error()})
				break
			}
			// The page the fetch ended at: a probe follows no refresh written in HTML.
			seed := base.Source
			if final.FinalURL != "" {
				seed = final.FinalURL
			}
			start := time.Now()
			rep, perr := runDiscoverWorker(ctx, discover.Request{Mode: discover.ModeProbe, SeedURLs: []string{seed}})
			lastNet = time.Now()
			hop := fetchHop{Step: "probe", ElapsedMS: time.Since(start).Milliseconds()}
			if perr != nil {
				hop.Note = "probe failed: " + inOneLine(perr.Error())
				hops = append(hops, hop)
				break
			}
			feeds := 0
			for _, c := range rep.Candidates {
				if c.Kind == "feed" {
					feeds++
				}
				if (c.Kind == "feed" || c.Kind == "sitemap") && len(candidates) < maxFetchCandidates {
					candidates = append(candidates, fetchCandidate{URL: c.URL, Kind: c.Kind, RecommendedShape: c.RecommendedShape})
				}
			}
			// A probe reads the sitemap list from robots.txt without fetching the sitemaps, so
			// they are reported from there.
			for _, sm := range rep.Robots.Sitemaps {
				known := false
				for _, c := range candidates {
					known = known || c.URL == sm
				}
				if !known && len(candidates) < maxFetchCandidates {
					candidates = append(candidates, fetchCandidate{URL: sm, Kind: "sitemap", RecommendedShape: "raw"})
				}
			}
			sitemaps := len(rep.Robots.Sitemaps)
			sit.FeedCount, sit.SitemapCount = intRef(feeds), intRef(sitemaps)
			sit.RobotsOutcome = rep.Robots.Outcome
			if rep.Robots.Policy == fetch.RobotsPolicyOptOut {
				// The operator opted this host out (DR-011): the effective answer is allow.
				sit.RobotsOutcome = fetch.RobotsOutcomeExplicitAllow
				hop.Note = "robots_policy=" + fetch.RobotsPolicyOptOut
			}
			hop.RobotsOutcome, hop.FeedCount, hop.SitemapCount = rep.Robots.Outcome, sit.FeedCount, sit.SitemapCount
			hop.Status = rep.Diagnosis.InitialStatus
			hops = append(hops, hop)
			continue
		}

		if d.Action == policy.ActionEscalateBrowser && len(drivers) > 0 {
			// One browser fetch per run. A driver that is set aside has not made it, so the next
			// one is started.
			var drv string
			var second fetch.WorkerResponse
			var serr error
			fetched := false
			for len(drivers) > 0 && !fetched {
				drv, drivers = drivers[0], drivers[1:]
				req := base
				req.Driver, req.Render = drv, drv == "chrome"
				req.ETag, req.LastModified = "", ""
				second, serr = fetchHopFor(req, 0)
				if why := setAside(final, second, serr); why != "" {
					hops[len(hops)-1].Note = why
				} else {
					fetched = true
					hops[plain].Note = ""
				}
			}
			if !fetched {
				// No browser read the page, and none is left to try: the policy decides as it
				// does without one.
				sit.BrowserAvailable = false
				continue
			}
			replaces, note := browserResultReplaces(final, second, serr, base.Shape)
			switch {
			case final.Reason == fetch.ReasonThinShell && plainIsComplete(final, second, serr, base.Shape):
				// The browser read the same page: it is short, not unrendered.
				final.Outcome, final.Reason = fetch.OutcomeFetched, ""
				note = "the browser read the same words: complete as fetched"
			case replaces:
				if second.Title == "" && second.FinalURL == final.FinalURL {
					// A driver need not report one. The plain fetch of the same page has it.
					second.Title = final.Title
				}
				final, finalErr, finalDriver = second, nil, drv
			}
			if note != "" {
				hops[len(hops)-1].Note = note
			}
			sit.Outcome, sit.Reason = final.Outcome, final.Reason
			// One browser attempt per run: whatever it returned, the policy now sees it as tried.
			drivers = nil
			sit.BrowserTried = true
			continue
		}
		break
	}

	next := policy.NextStep(decision, sit, sourceContentType(final), drivers, probed)
	return fetchResult{
		WorkerResponse: final,
		Driver:         finalDriver,
		Next:           next,
		NextCommand:    nextCommand(next, base.Source),
		Hops:           hops,
		Candidates:     candidates,
	}, finalErr
}

// autoSleep and autoSince are the clock -auto paces its hops with. Tests may substitute them.
var (
	autoSince = time.Since
	autoSleep = func(ctx context.Context, d time.Duration) error {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}
)

// printHops writes one line per -auto hop for a person or an agent reading stderr.
func printHops(w io.Writer, hops []fetchHop) {
	for _, h := range hops {
		switch h.Step {
		case "fetch":
			line := fmt.Sprintf("auto: fetch %s -> %s", h.Driver, h.Outcome)
			if h.Reason != "" {
				line += " (" + h.Reason + ")"
			}
			if h.Status > 0 {
				line += fmt.Sprintf(" status=%d", h.Status)
			}
			if h.ContentBytes != nil {
				line += fmt.Sprintf(" content_bytes=%d", *h.ContentBytes)
			}
			if h.Note != "" {
				line += ", " + h.Note
			}
			fmt.Fprintln(w, line)
		case "decide":
			if h.Action != "" {
				fmt.Fprintf(w, "auto: decide (%s) -> %s\n", h.By, h.Action)
			} else {
				fmt.Fprintf(w, "auto: decide (%s) -> needs %s\n", h.By, h.Missing)
			}
		case "probe":
			if h.FeedCount != nil && h.SitemapCount != nil {
				fmt.Fprintf(w, "auto: probe -> robots=%s feeds=%d sitemaps=%d\n", h.RobotsOutcome, *h.FeedCount, *h.SitemapCount)
			} else {
				fmt.Fprintf(w, "auto: probe -> %s\n", h.Note)
			}
		}
	}
}

// typedLine is the one-line typed summary printed on stderr when a fetch does not end cleanly.
func typedLine(r fetchResult) string {
	line := "outcome=" + r.Outcome
	if r.Reason != "" {
		line += " reason=" + r.Reason
	}
	if r.Status > 0 {
		line += fmt.Sprintf(" status=%d", r.Status)
	}
	if r.RetryAfterS > 0 {
		line += fmt.Sprintf(" retry_after_s=%d", r.RetryAfterS)
	}
	line += " next=" + r.Next
	if r.NextCommand != "" {
		line += " (" + r.NextCommand + ")"
	}
	return line
}
