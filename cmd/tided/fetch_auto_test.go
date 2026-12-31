package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tided-io/tided/internal/discover"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/policy"
	"github.com/tided-io/tided/internal/store"
)

// autoFixture replaces the worker, the probe and the installed-driver list for one test and
// records what -auto asked of each.
type autoFixture struct {
	fetches []fetch.WorkerRequest
	probes  int
	seeds   []string // the address each probe asked about
	waits   []time.Duration
}

func page(text string) fetch.WorkerResponse {
	return fetch.WorkerResponse{
		Files:       []fetch.WorkerFile{{Path: store.Path, Content: []byte(text), MIMEType: "text/plain"}},
		ContentType: "text/plain",
		Outcome:     fetch.OutcomeFetched,
		Status:      200,
		Signals:     &fetch.Signals{SourceContentType: "text/html", HTML: &fetch.HTMLSignals{VisibleTextBytes: len(text), LinkCount: 4}},
	}
}

func shell() fetch.WorkerResponse {
	return fetch.WorkerResponse{
		Files:       []fetch.WorkerFile{{Path: store.Path, Content: []byte(""), MIMEType: "text/plain"}},
		ContentType: "text/plain",
		Outcome:     fetch.OutcomeIncomplete,
		Reason:      fetch.ReasonThinShell,
		Status:      200,
		Signals:     &fetch.Signals{SourceContentType: "text/html", HTML: &fetch.HTMLSignals{ScriptCount: 3}},
	}
}

func refusal(status int) (fetch.WorkerResponse, error) {
	class, reason := fetch.StatusClass(status)
	return fetch.WorkerResponse{}, fetch.ErrorFromResponse(fetch.WorkerResponse{
		Error:   fmt.Sprintf("https://example.org/x: status %d", status),
		Outcome: class, Reason: reason, Status: status,
	})
}

func installAutoFixture(t *testing.T, drivers []string, worker func(fetch.WorkerRequest) (fetch.WorkerResponse, error), probe func() (discover.Report, error)) *autoFixture {
	t.Helper()
	t.Setenv("TIDED_GRAPHULA_BIN", "none")
	fx := &autoFixture{}
	origWorker, origProbe, origDrivers := runFetchWorker, runDiscoverWorker, availableBrowserDrivers
	origSleep, origSince := autoSleep, autoSince
	t.Cleanup(func() {
		runFetchWorker, runDiscoverWorker, availableBrowserDrivers = origWorker, origProbe, origDrivers
		autoSleep, autoSince = origSleep, origSince
	})
	// No time passes between hops unless a test says so: every gap is waited out in full.
	autoSince = func(time.Time) time.Duration { return 0 }
	autoSleep = func(_ context.Context, d time.Duration) error {
		fx.waits = append(fx.waits, d)
		return nil
	}
	runFetchWorker = func(_ context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		fx.fetches = append(fx.fetches, req)
		return worker(req)
	}
	runDiscoverWorker = func(_ context.Context, req discover.Request) (discover.Report, error) {
		fx.probes++
		fx.seeds = append(fx.seeds, req.SeedURLs...)
		if req.Mode != discover.ModeProbe || len(req.SeedURLs) != 1 {
			t.Errorf("auto asked discovery for %+v, want one probe of one URL", req)
		}
		if probe == nil {
			t.Errorf("auto probed when the decision did not need the probe")
			return discover.Report{}, errors.New("unexpected probe")
		}
		return probe()
	}
	availableBrowserDrivers = func() []string { return append([]string{}, drivers...) }
	return fx
}

func runAutoJSON(t *testing.T, args ...string) (fetchResult, error, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := runFetchOneShot(args, &stdout, &stderr)
	var res fetchResult
	if stdout.Len() > 0 {
		if jerr := json.Unmarshal(stdout.Bytes(), &res); jerr != nil {
			t.Fatalf("stdout is not one JSON object: %v\n%s", jerr, stdout.String())
		}
	}
	return res, err, stderr.String()
}

func hopSteps(hops []fetchHop) string {
	var parts []string
	for _, h := range hops {
		switch h.Step {
		case "fetch":
			parts = append(parts, "fetch:"+h.Driver+":"+h.Outcome)
		case "decide":
			parts = append(parts, "decide:"+h.Action+h.Missing)
		default:
			parts = append(parts, h.Step)
		}
	}
	return strings.Join(parts, " ")
}

func TestFetchAutoCleanPageIsOneRequest(t *testing.T) {
	fx := installAutoFixture(t, []string{"chrome"}, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return page("A full page of kept text."), nil
	}, nil)
	res, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json")
	if err != nil || res.Outcome != fetch.OutcomeFetched || res.Next != policy.NextDone || res.Driver != "http" {
		t.Fatalf("clean page: err=%v result=%+v", err, res)
	}
	if len(fx.fetches) != 1 || fx.probes != 0 || hopSteps(res.Hops) != "fetch:http:fetched" {
		t.Fatalf("clean page: fetches=%d probes=%d hops=%q", len(fx.fetches), fx.probes, hopSteps(res.Hops))
	}
}

func TestFetchAutoShellGetsOneBrowserFetch(t *testing.T) {
	fx := installAutoFixture(t, []string{"cdp", "playwright"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		if req.Driver == "cdp" {
			return page(strings.Repeat("Rendered fares table. ", 30)), nil
		}
		return shell(), nil
	}, nil)
	res, err, _ := runAutoJSON(t, "https://example.org/app", "-auto", "-json")
	if err != nil || res.Outcome != fetch.OutcomeFetched || res.Driver != "cdp" || res.Next != policy.NextDone {
		t.Fatalf("shell: err=%v outcome=%q driver=%q next=%q", err, res.Outcome, res.Driver, res.Next)
	}
	if got := hopSteps(res.Hops); got != "fetch:http:incomplete decide:escalate_browser_driver fetch:cdp:fetched decide:adopt_page" {
		t.Fatalf("shell hops = %q", got)
	}
	if len(fx.fetches) != 2 || fx.fetches[1].Driver != "cdp" || fx.fetches[1].Render || fx.probes != 0 {
		t.Fatalf("shell: fetches=%+v probes=%d", fx.fetches, fx.probes)
	}
	for _, h := range res.Hops {
		if h.Step == "decide" && h.By != policy.DecidedByTable {
			t.Fatalf("with no graphula binary the table decides; hop says by=%q", h.By)
		}
	}
}

// The title comes from the document that is returned. A driver that reports none leaves the one the
// plain fetch read, if both read the same page.
func TestFetchAutoKeepsATitle(t *testing.T) {
	const asked, moved = "https://example.org/app", "https://example.org/moved"
	for _, tc := range []struct{ title, final, want string }{
		{"", asked, "Fares"},
		{"", moved, ""},
		{"Fares of today", asked, "Fares of today"},
		{"Fares of today", moved, "Fares of today"},
	} {
		installAutoFixture(t, []string{"cdp"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
			resp := shell()
			resp.Title, resp.FinalURL = "Fares", asked
			if req.Driver == "cdp" {
				resp = page(strings.Repeat("Rendered fares table. ", 30))
				resp.Title, resp.FinalURL = tc.title, tc.final
			}
			return resp, nil
		}, nil)
		res, err, _ := runAutoJSON(t, asked, "-auto", "-json")
		if err != nil || res.Driver != "cdp" || res.Title != tc.want {
			t.Errorf("the driver reports %q at %s: err=%v driver=%q title=%q, want %q", tc.title, tc.final, err, res.Driver, res.Title, tc.want)
		}
	}
}

// Without -json the title is on stderr, and stdout holds the page alone.
func TestOneShotFetchSaysTheTitle(t *testing.T) {
	installAutoFixture(t, nil, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		resp := page("The ferry leaves at nine.")
		resp.Title = "Harbour notes"
		return resp, nil
	}, nil)
	var stdout, stderr bytes.Buffer
	if err := runFetchOneShot([]string{"https://example.org/x"}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "The ferry leaves at nine." || stderr.String() != "fetch: title=Harbour notes\n" {
		t.Errorf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func noRouteProbe() (discover.Report, error) {
	return discover.Report{Robots: discover.RobotsSummary{Outcome: fetch.RobotsOutcomeExplicitAllow, Allowed: true}}, nil
}

func TestFetchAutoForbiddenTriesAStatusReportingBrowserOnce(t *testing.T) {
	fx := installAutoFixture(t, []string{"chrome", "cdp", "playwright"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return refusal(403)
	}, noRouteProbe)
	res, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json")
	var fe *fetch.FetchError
	if !errors.As(err, &fe) || fe.Reason != fetch.ReasonForbidden {
		t.Fatalf("a refused page must return the typed refusal: %v", err)
	}
	if res.Outcome != fetch.OutcomeFailedPermanent || res.Reason != fetch.ReasonForbidden || res.Status != 403 || res.Driver != "http" {
		t.Fatalf("refused: %+v", res.WorkerResponse)
	}
	// One browser attempt, with the first driver that reports a status, then the probe. The
	// built-in driver is passed over and the next installed driver is not tried.
	if len(fx.fetches) != 2 || fx.fetches[1].Driver != "cdp" || fx.fetches[1].Render || fx.probes != 1 {
		t.Fatalf("refused: fetches=%+v probes=%d", fx.fetches, fx.probes)
	}
	if res.Next != policy.NextStop {
		t.Fatalf("refused twice with nothing found: next=%q", res.Next)
	}
	if got := hopSteps(res.Hops); got != "fetch:http:failed_permanent decide:escalate_browser_driver fetch:cdp:failed_permanent decide:feed_count probe decide:stop_refused" {
		t.Fatalf("refused hops = %q", got)
	}
	if len(res.Files) != 0 {
		t.Fatalf("a refused fetch returned %d file(s)", len(res.Files))
	}
}

// The built-in driver reads the rendered DOM and no status, so a refusal page and the page look
// the same to it. After a refusal it is not started, and the refusal is the answer.
func TestFetchAutoForbiddenStartsNoStatusBlindBrowser(t *testing.T) {
	fx := installAutoFixture(t, []string{"chrome"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		if req.Render || req.Driver != "" {
			return page("Access denied. You do not have permission to view this page."), nil
		}
		return refusal(403)
	}, noRouteProbe)
	res, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json")
	if err == nil || res.Outcome != fetch.OutcomeFailedPermanent || res.Reason != fetch.ReasonForbidden || res.Status != 403 || res.Next != policy.NextStop {
		t.Fatalf("refused with only the built-in browser: err=%v result=%+v next=%q", err, res.WorkerResponse, res.Next)
	}
	if len(fx.fetches) != 1 || fx.probes != 1 || len(res.Files) != 0 {
		t.Fatalf("fetches=%d probes=%d files=%d, want one fetch, one probe and no content", len(fx.fetches), fx.probes, len(res.Files))
	}
	if got := hopSteps(res.Hops); got != "fetch:http:failed_permanent decide:feed_count probe decide:stop_refused" {
		t.Fatalf("hops = %q", got)
	}

	// A plain fetch of the same page names the probe as the next step, not a render.
	plain, _, _ := runAutoJSON(t, "https://example.org/x", "-json")
	if plain.Next != policy.NextAuto {
		t.Fatalf("plain 403 with only the built-in browser: next=%q, want %q", plain.Next, policy.NextAuto)
	}
}

func TestFetchAutoAdoptsABrowserResultAfterARefusalOnlyWithItsOwn2xx(t *testing.T) {
	for _, tc := range []struct {
		name    string
		browser func() (fetch.WorkerResponse, error)
		adopted bool
	}{
		{"a page with status 200", func() (fetch.WorkerResponse, error) { return page("The page, served to the browser."), nil }, true},
		{"a page with no status", func() (fetch.WorkerResponse, error) {
			r := page("Access denied.")
			r.Status = 0
			return r, nil
		}, false},
		{"a page with status 403", func() (fetch.WorkerResponse, error) {
			r := page("Access denied.")
			r.Status = 403
			return r, nil
		}, false},
		{"an empty success", func() (fetch.WorkerResponse, error) {
			return fetch.WorkerResponse{Files: []fetch.WorkerFile{{Path: store.Path, Content: nil}}, Status: 200}, nil
		}, false},
		{"no files at all", func() (fetch.WorkerResponse, error) { return fetch.WorkerResponse{}, nil }, false},
	} {
		fx := installAutoFixture(t, []string{"cdp"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
			if req.Driver == "cdp" {
				return tc.browser()
			}
			return refusal(403)
		}, noRouteProbe)
		res, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json")
		if tc.adopted {
			if err != nil || res.Outcome != fetch.OutcomeFetched || res.Driver != "cdp" || res.Next != policy.NextDone || len(res.Files) != 1 {
				t.Errorf("%s: err=%v outcome=%q driver=%q next=%q", tc.name, err, res.Outcome, res.Driver, res.Next)
			}
			continue
		}
		if err == nil || res.Outcome != fetch.OutcomeFailedPermanent || res.Reason != fetch.ReasonForbidden || res.Status != 403 ||
			res.Driver != "http" || res.Next != policy.NextStop || len(res.Files) != 0 {
			t.Errorf("%s: the refusal must stand: err=%v result=%+v driver=%q next=%q", tc.name, err, res.WorkerResponse, res.Driver, res.Next)
		}
		if len(fx.fetches) != 2 || fx.probes != 1 {
			t.Errorf("%s: fetches=%d probes=%d", tc.name, len(fx.fetches), fx.probes)
		}
	}
}

func shortPage(text string) fetch.WorkerResponse {
	r := shell()
	r.Files = []fetch.WorkerFile{{Path: store.Path, Content: []byte(text), MIMEType: "text/plain"}}
	r.Signals.HTML.VisibleTextBytes = len(text)
	return r
}

// A short page that carries a script is marked incomplete by the plain fetch. When a browser
// reads the same text, the page is complete as it was fetched.
func TestFetchAutoShortPageThatRendersTheSameIsComplete(t *testing.T) {
	fx := installAutoFixture(t, []string{"chrome"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		if req.Render {
			r := page("Opening hours: nine to five.\n")
			r.Status = 0
			return r, nil
		}
		return shortPage("Opening hours: nine to five."), nil
	}, nil)
	res, err, _ := runAutoJSON(t, "https://example.org/hours", "-auto", "-json")
	if err != nil || res.Outcome != fetch.OutcomeFetched || res.Reason != "" || res.Driver != "http" || res.Next != policy.NextDone {
		t.Fatalf("short page: err=%v outcome=%q reason=%q driver=%q next=%q", err, res.Outcome, res.Reason, res.Driver, res.Next)
	}
	if got := hopSteps(res.Hops); got != "fetch:http:incomplete decide:escalate_browser_driver fetch:chrome:fetched decide:adopt_page" {
		t.Fatalf("short page hops = %q", got)
	}
	if len(fx.fetches) != 2 || fx.probes != 0 {
		t.Fatalf("short page: fetches=%d probes=%d", len(fx.fetches), fx.probes)
	}

	// A render that reads differently and no longer is not that evidence: the page stays incomplete.
	installAutoFixture(t, []string{"chrome"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		if req.Render {
			return page("Loading"), nil
		}
		return shortPage("Enable scripts to view this application."), nil
	}, noRouteProbe)
	res, err, _ = runAutoJSON(t, "https://example.org/app", "-auto", "-json")
	if err != nil || res.Outcome != fetch.OutcomeIncomplete || res.Reason != fetch.ReasonThinShell || res.Next != policy.NextStop {
		t.Fatalf("unsettled render: err=%v outcome=%q reason=%q next=%q", err, res.Outcome, res.Reason, res.Next)
	}
}

func TestFetchAutoEmptyFileOfANonPageShapeEndsThere(t *testing.T) {
	empty := func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return fetch.WorkerResponse{
			Files: []fetch.WorkerFile{{Path: store.Path, Content: nil}}, Outcome: fetch.OutcomeIncomplete, Reason: fetch.ReasonEmptyBody, Status: 204,
		}, nil
	}
	fx := installAutoFixture(t, []string{"chrome", "cdp"}, empty, nil)
	res, err, _ := runAutoJSON(t, "https://example.org/file.bin", "-auto", "-json", "-shape", "raw")
	if err != nil || res.Outcome != fetch.OutcomeIncomplete || res.Reason != fetch.ReasonEmptyBody || res.Next != policy.NextStop {
		t.Fatalf("empty raw file: err=%v outcome=%q reason=%q next=%q", err, res.Outcome, res.Reason, res.Next)
	}
	if len(fx.fetches) != 1 || fx.probes != 0 {
		t.Fatalf("empty raw file: fetches=%d probes=%d, want one request and no probe", len(fx.fetches), fx.probes)
	}
	plain, _, _ := runAutoJSON(t, "https://example.org/file.bin", "-json", "-shape", "raw")
	if plain.Next != policy.NextStop {
		t.Fatalf("plain empty raw file: next=%q", plain.Next)
	}
}

// A browser driver's own refusal is final for a plain fetch: -auto has no step left for it.
func TestFetchJSONAfterABrowserRefusalSaysStop(t *testing.T) {
	installAutoFixture(t, []string{"chrome", "cdp"}, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return refusal(403)
	}, nil)
	res, err, _ := runAutoJSON(t, "https://example.org/x", "-driver", "cdp", "-json")
	if err == nil || res.Reason != fetch.ReasonForbidden || res.Driver != "cdp" || res.Next != policy.NextStop || res.NextCommand != "" {
		t.Fatalf("browser refusal: err=%v reason=%q driver=%q next=%q command=%q", err, res.Reason, res.Driver, res.Next, res.NextCommand)
	}
}

func TestFetchAutoWithoutBrowserProbesForAFeed(t *testing.T) {
	fx := installAutoFixture(t, nil, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return shell(), nil
	}, func() (discover.Report, error) {
		return discover.Report{
			Robots: discover.RobotsSummary{Outcome: fetch.RobotsOutcomeExplicitAllow, Allowed: true, Sitemaps: []string{"https://example.org/sitemap.xml"}},
			Candidates: []discover.Candidate{
				{URL: "https://example.org/feed.xml", Kind: "feed", RecommendedShape: "feed"},
				{URL: "https://example.org/about", Kind: "page", RecommendedShape: "page"},
			},
		}, nil
	})
	res, err, _ := runAutoJSON(t, "https://example.org/app", "-auto", "-json")
	if err != nil {
		t.Fatalf("an incomplete page is still a result: %v", err)
	}
	if res.Outcome != fetch.OutcomeIncomplete || res.Reason != fetch.ReasonThinShell || res.Next != policy.NextDiscoverSurface {
		t.Fatalf("no browser: outcome=%q reason=%q next=%q", res.Outcome, res.Reason, res.Next)
	}
	if got := hopSteps(res.Hops); got != "fetch:http:incomplete decide:feed_count probe decide:adopt_feed" {
		t.Fatalf("no browser hops = %q", got)
	}
	if len(res.Candidates) != 2 || res.Candidates[0].URL != "https://example.org/feed.xml" || res.Candidates[1].Kind != "sitemap" ||
		res.Candidates[1].URL != "https://example.org/sitemap.xml" || !strings.Contains(res.NextCommand, "discover -mode surface 'https://example.org/app'") {
		t.Fatalf("candidates=%+v next_command=%q", res.Candidates, res.NextCommand)
	}
	if len(fx.fetches) != 1 || fx.probes != 1 {
		t.Fatalf("no browser: fetches=%d probes=%d", len(fx.fetches), fx.probes)
	}
}

// The plain fetch follows a refresh written in HTML and a probe does not, so the probe is asked
// about the page the fetch ended at.
func TestFetchAutoProbesThePageTheFetchEndedAt(t *testing.T) {
	for _, tc := range []struct{ final, want string }{
		{"https://example.org/guide", "https://example.org/guide"},
		{"", "https://example.org/x"},
	} {
		fx := installAutoFixture(t, nil, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
			r := shell()
			r.FinalURL = tc.final
			return r, nil
		}, noRouteProbe)
		if _, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json"); err != nil {
			t.Fatal(err)
		}
		if len(fx.seeds) != 1 || fx.seeds[0] != tc.want {
			t.Errorf("final url %q: the probe asked about %q, want %q", tc.final, fx.seeds, tc.want)
		}
	}
}

func TestFetchAutoPacesHopsByCrawlDelay(t *testing.T) {
	// Default gap: the host interval between the HTTP fetch and the browser fetch.
	fx := installAutoFixture(t, []string{"cdp"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		if req.Driver == "cdp" {
			return page(strings.Repeat("Rendered. ", 40)), nil
		}
		return shell(), nil
	}, nil)
	if _, err, _ := runAutoJSON(t, "https://example.org/app", "-auto", "-json"); err != nil {
		t.Fatal(err)
	}
	if len(fx.waits) != 1 || fx.waits[0] != fetch.DefaultMinInterval {
		t.Fatalf("default pacing waits = %v, want one wait of %s", fx.waits, fetch.DefaultMinInterval)
	}

	// The site's Crawl-delay, reported by the first fetch, sets the gap before every later hop.
	fx = installAutoFixture(t, []string{"cdp"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		r := shell()
		r.CrawlDelayMS = 4000
		return r, nil
	}, func() (discover.Report, error) {
		return discover.Report{Robots: discover.RobotsSummary{Outcome: fetch.RobotsOutcomeExplicitAllow, Allowed: true}}, nil
	})
	if _, err, _ := runAutoJSON(t, "https://example.org/app", "-auto", "-json"); err != nil {
		t.Fatal(err)
	}
	if len(fx.waits) != 2 || fx.waits[0] != 4*time.Second || fx.waits[1] != 4*time.Second {
		t.Fatalf("crawl-delay pacing waits = %v, want two waits of 4s (browser fetch, probe)", fx.waits)
	}

	// A clean page makes one request and waits for nothing.
	fx = installAutoFixture(t, []string{"cdp"}, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return page("A full page of kept text."), nil
	}, nil)
	if _, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json"); err != nil || len(fx.waits) != 0 {
		t.Fatalf("clean page: err=%v waits=%v", err, fx.waits)
	}
}

func TestFetchAutoStopsWithoutExtraRequests(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		reason string
		next   string
		hops   string
	}{
		{"404", 404, fetch.ReasonNotFound, policy.NextRelocate, "fetch:http:failed_permanent decide:run_relocate"},
		{"429", 429, fetch.ReasonRateLimited, policy.NextWait, "fetch:http:failed_retryable decide:backoff_retry"},
		{"503", 503, fetch.ReasonServerError, policy.NextRetry, "fetch:http:failed_retryable decide:backoff_retry"},
		{"401", 401, fetch.ReasonAuthRequired, policy.NextStop, "fetch:http:failed_permanent decide:stop_refused"},
	} {
		fx := installAutoFixture(t, []string{"chrome"}, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
			return refusal(tc.status)
		}, nil)
		res, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json")
		if err == nil || res.Reason != tc.reason || res.Next != tc.next || hopSteps(res.Hops) != tc.hops {
			t.Fatalf("%s: err=%v reason=%q next=%q hops=%q", tc.name, err, res.Reason, res.Next, hopSteps(res.Hops))
		}
		if len(fx.fetches) != 1 || fx.probes != 0 {
			t.Fatalf("%s: fetches=%d probes=%d, want one request and no probe", tc.name, len(fx.fetches), fx.probes)
		}
	}

	// A robots refusal ends the run: no browser, no probe.
	fx := installAutoFixture(t, []string{"chrome"}, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return fetch.WorkerResponse{}, fetch.ErrorFromResponse(fetch.WorkerResponse{
			Error: "https://example.org/private/x: disallowed by robots.txt", Outcome: fetch.OutcomeFailedPermanent, Reason: fetch.ReasonRobotsDisallow,
		})
	}, nil)
	res, err, _ := runAutoJSON(t, "https://example.org/private/x", "-auto", "-json")
	if err == nil || res.Next != policy.NextStop || len(fx.fetches) != 1 || fx.probes != 0 || hopSteps(res.Hops) != "fetch:http:failed_permanent decide:stop_robots_disallow" {
		t.Fatalf("robots: err=%v next=%q fetches=%d probes=%d hops=%q", err, res.Next, len(fx.fetches), fx.probes, hopSteps(res.Hops))
	}
}

func TestFetchAutoKeepsHTTPResultWhenBrowserAddsNothing(t *testing.T) {
	installAutoFixture(t, []string{"chrome"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return shell(), nil
	}, func() (discover.Report, error) {
		return discover.Report{Robots: discover.RobotsSummary{Outcome: fetch.RobotsOutcomeAbsent, Allowed: true}}, nil
	})
	res, err, _ := runAutoJSON(t, "https://example.org/app", "-auto", "-json")
	if err != nil || res.Driver != "http" || res.Outcome != fetch.OutcomeIncomplete || res.Next != policy.NextStop {
		t.Fatalf("browser added nothing: err=%v driver=%q outcome=%q next=%q hops=%q", err, res.Driver, res.Outcome, res.Next, hopSteps(res.Hops))
	}
}

func TestFetchAutoRefusesConflictingFlagsAndUnusableGraph(t *testing.T) {
	installAutoFixture(t, nil, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return shell(), nil
	}, nil)
	for _, args := range [][]string{
		{"https://example.org/x", "-auto", "-driver", "cdp"},
		{"https://example.org/x", "-auto", "-render"},
		{"https://example.org/x", "-auto", "-capture", "package"},
		{"https://example.org/x", "-auto", "-reader", "pdf"},
	} {
		if _, err, _ := runAutoJSON(t, args...); err == nil || !strings.Contains(err.Error(), "-auto chooses the driver itself") {
			t.Fatalf("%v: err = %v", args, err)
		}
	}
	if _, err, _ := runAutoJSON(t, "https://example.org/x", "-graph", "x.json"); err == nil || !strings.Contains(err.Error(), "-graph applies to -auto") {
		t.Fatalf("-graph without -auto: err = %v", err)
	}
}

func TestFetchJSONTypesAFailedSingleFetch(t *testing.T) {
	installAutoFixture(t, []string{"chrome"}, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return fetch.WorkerResponse{}, fetch.ErrorFromResponse(fetch.WorkerResponse{
			Error: "https://example.org/x: status 429", Outcome: fetch.OutcomeFailedRetryable, Reason: fetch.ReasonRateLimited, Status: 429, RetryAfterS: 60,
		})
	}, nil)
	res, err, _ := runAutoJSON(t, "https://example.org/x", "-json")
	if err == nil || res.Outcome != fetch.OutcomeFailedRetryable || res.Reason != fetch.ReasonRateLimited || res.Status != 429 || res.RetryAfterS != 60 || res.Next != policy.NextWait || len(res.Hops) != 0 {
		t.Fatalf("typed failure: err=%v result=%+v", err, res)
	}

	// Without -json the same answer is one typed line on stderr and nothing on stdout.
	var stdout, stderr bytes.Buffer
	if err := runFetchOneShot([]string{"https://example.org/x"}, &stdout, &stderr); err == nil {
		t.Fatal("expected the fetch error")
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "outcome=failed_retryable reason=rate_limited status=429 retry_after_s=60 next=wait") {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestFetchJSONSuggestsTheNextStepForAShell(t *testing.T) {
	installAutoFixture(t, []string{"chrome"}, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return shell(), nil
	}, nil)
	res, err, _ := runAutoJSON(t, "https://example.org/it's", "-json")
	if err != nil || res.Outcome != fetch.OutcomeIncomplete || res.Next != policy.NextRender {
		t.Fatalf("shell: err=%v outcome=%q next=%q", err, res.Outcome, res.Next)
	}
	if want := `tided fetch 'https://example.org/it'\''s' -driver chrome -json`; res.NextCommand != want {
		t.Fatalf("next_command = %q, want %q", res.NextCommand, want)
	}

	// A result a browser already produced does not point at another browser.
	res, err, _ = runAutoJSON(t, "https://example.org/x", "-driver", "chrome", "-json")
	if err != nil || res.Driver != "chrome" || res.Next == policy.NextRender || strings.HasPrefix(res.Next, policy.NextDriverPrefix) {
		t.Fatalf("rendered shell: err=%v driver=%q next=%q", err, res.Driver, res.Next)
	}

	// A runner that reports no outcome (an older external driver) is still typed.
	installAutoFixture(t, nil, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return fetch.WorkerResponse{Files: []fetch.WorkerFile{{Path: store.Path, Content: []byte("body text")}}}, nil
	}, nil)
	res, err, _ = runAutoJSON(t, "https://example.org/x", "-driver", "legacy", "-json")
	if err != nil || res.Outcome != fetch.OutcomeFetched || res.Next != policy.NextDone || res.Driver != "legacy" {
		t.Fatalf("legacy driver: err=%v outcome=%q next=%q driver=%q", err, res.Outcome, res.Next, res.Driver)
	}
}

// A one-shot fetch made with a robots.txt check skipped says so: the robots_policy field with
// -json, one line on stderr without it. The text on stdout stays the page.
func TestOneShotFetchMarksOptedOutContent(t *testing.T) {
	marked := true
	installAutoFixture(t, nil, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		resp := fetch.WorkerResponse{
			Files:   []fetch.WorkerFile{{Path: store.Path, Content: []byte(strings.Repeat("kept page text ", 40)), MIMEType: "text/plain"}},
			Outcome: fetch.OutcomeFetched,
		}
		if marked {
			resp.RobotsPolicy = fetch.RobotsPolicyOptOut
		}
		return resp, nil
	}, nil)

	res, err, _ := runAutoJSON(t, "https://example.org/x", "-json")
	if err != nil || res.RobotsPolicy != fetch.RobotsPolicyOptOut {
		t.Fatalf("-json: err=%v robots_policy=%q", err, res.RobotsPolicy)
	}
	var stdout, stderr bytes.Buffer
	if err := runFetchOneShot([]string{"https://example.org/x"}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr.String(), "fetch: robots_policy=operator_opt_out") || strings.Contains(stdout.String(), "robots_policy") || !strings.Contains(stdout.String(), "kept page text") {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	marked = false
	stdout.Reset()
	stderr.Reset()
	if err := runFetchOneShot([]string{"https://example.org/x"}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stderr.String(), "robots_policy") {
		t.Fatalf("an enforced fetch was marked: stderr=%q", stderr.String())
	}
}
