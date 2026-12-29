package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/tided-io/tided/internal/discover"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/policy"
	"github.com/tided-io/tided/internal/store"
)

func TestAvailableBrowserDriversStartWithTheOwnDriver(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fixture is a shell script")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "stand-in")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	absent := filepath.Join(dir, "absent")
	set := func(browser, cdp, playwright, builtin string) {
		t.Setenv("TIDED_DRIVER_BROWSER", browser)
		t.Setenv("TIDED_DRIVER_CDP", cdp)
		t.Setenv("TIDED_DRIVER_PLAYWRIGHT", playwright)
		t.Setenv("TIDED_BROWSER", builtin)
	}
	for _, tc := range []struct {
		name                              string
		browser, cdp, playwright, builtin string
		want                              []string
	}{
		{"everything installed", exe, exe, exe, exe, []string{"browser", "chrome", "cdp", "playwright"}},
		{"without the own driver", absent, exe, exe, exe, []string{"chrome", "cdp", "playwright"}},
		{"the own driver and no built-in browser", exe, absent, absent, "none", []string{"browser"}},
		{"nothing installed", absent, absent, absent, "none", nil},
	} {
		set(tc.browser, tc.cdp, tc.playwright, tc.builtin)
		if got := availableBrowserDrivers(); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: drivers = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// noAnswer is the error of a driver that broke off, as the worker reports it.
type noAnswer struct{ error }

func (noAnswer) Is(target error) bool { return target == fetch.ErrNoAnswer }

func TestFetchAutoStartsTheNextDriverWhenOneIsSetAside(t *testing.T) {
	refused := func(reason string, status int) error {
		return fetch.ErrorFromResponse(fetch.WorkerResponse{Error: "said by the driver", Outcome: fetch.OutcomeFailedConfig, Reason: reason, Status: status})
	}
	for _, tc := range []struct {
		name  string
		err   error
		hop   string // what the own driver's hop is called
		aside string // how its note begins; empty when it made the one browser fetch
	}{
		{"does not serve the request", refused(fetch.ReasonInvalidRequest, 0), "failed_config", "set aside, the page was not fetched: "},
		{"cannot start", refused(fetch.ReasonDriverMissing, 0), "failed_config", "set aside, the page was not fetched: "},
		{"finds no browser", refused(fetch.ReasonNoBrowser, 0), "failed_config", "set aside, the page was not fetched: "},
		{"breaks off", noAnswer{errors.New("said by the driver")}, "failed_retryable", "set aside, it gave no answer: "},
		{"refused, and shows the status the site gave", refused(fetch.ReasonInvalidRequest, 403), "failed_config", ""},
		{"calls a browser it did not find something to try again", fetch.ErrorFromResponse(fetch.WorkerResponse{Error: "said by the driver", Outcome: fetch.OutcomeFailedRetryable, Reason: fetch.ReasonNoBrowser}), "failed_retryable", ""},
		{"found the page over a limit", refused(fetch.ReasonTooLarge, 0), "failed_config", ""},
		{"failed to read it", fetch.ErrorFromResponse(fetch.WorkerResponse{Error: "said by the driver", Outcome: fetch.OutcomeFailedRetryable, Reason: fetch.ReasonTimeout}), "failed_retryable", ""},
	} {
		fx := installAutoFixture(t, []string{"browser", "chrome"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
			switch req.Driver {
			case "browser":
				return fetch.WorkerResponse{}, tc.err
			case "chrome":
				return page(strings.Repeat("Rendered timetable. ", 30)), nil
			}
			return shell(), nil
		}, noRouteProbe)
		res, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json")
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if tc.aside == "" {
			if len(fx.fetches) != 2 || res.Outcome != fetch.OutcomeIncomplete || strings.Contains(res.Hops[2].Note, "set aside") {
				t.Errorf("%s: fetches=%d outcome=%q hop=%+v, want the plain page and no second browser", tc.name, len(fx.fetches), res.Outcome, res.Hops[2])
			}
			continue
		}
		want := "fetch:http:incomplete decide:escalate_browser_driver fetch:browser:" + tc.hop + " fetch:chrome:fetched decide:adopt_page"
		if got := hopSteps(res.Hops); got != want || res.Driver != "chrome" || res.Next != policy.NextDone {
			t.Errorf("%s: hops = %q driver=%q next=%q, want %q and the built-in browser's page", tc.name, got, res.Driver, res.Next, want)
			continue
		}
		if note := res.Hops[2].Note; note != tc.aside+"said by the driver" {
			t.Errorf("%s: the hop's note is %q", tc.name, note)
		}
	}
}

// After a refusal one browser asks for the page and no second one does. A driver that broke off may
// have asked, so only a driver that asked the site for nothing makes room for the next.
func TestFetchAutoStartsNoSecondBrowserAfterARefusal(t *testing.T) {
	cannotStart := fetch.ErrorFromResponse(fetch.WorkerResponse{Error: "said by the driver", Outcome: fetch.OutcomeFailedConfig, Reason: fetch.ReasonDriverMissing})
	for _, tc := range []struct {
		name    string
		answers map[string]error
		hops    string
	}{
		{"the first driver breaks off", map[string]error{"browser": noAnswer{errors.New("said by the driver")}}, "fetch:browser:failed_retryable"},
		{"the second one, after one that cannot start", map[string]error{"browser": cannotStart, "cdp": noAnswer{errors.New("said by the driver")}}, "fetch:browser:failed_config fetch:cdp:failed_retryable"},
	} {
		fx := installAutoFixture(t, []string{"browser", "cdp", "playwright"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
			if err := tc.answers[req.Driver]; err != nil {
				return fetch.WorkerResponse{}, err
			}
			return refusal(403)
		}, noRouteProbe)
		res, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json")
		want := "fetch:http:failed_permanent decide:escalate_browser_driver " + tc.hops + " decide:feed_count probe decide:stop_refused"
		if got := hopSteps(res.Hops); got != want || reasonOf(err) != fetch.ReasonForbidden || res.Next != policy.NextStop || len(fx.fetches) != len(tc.answers)+1 {
			t.Errorf("%s: hops = %q next=%q err=%v, want %q and the refusal", tc.name, got, res.Next, err, want)
		}
	}
}

// A hop quotes a driver or a probe on one line of its own, whatever that program writes.
func TestHopQuotesAnotherProgramOnOneLine(t *testing.T) {
	const forged = "auto: fetch http -> fetched status=200"
	words := "Traceback:\n  no page\r\n" + forged + "\x1b[2J " + strings.Repeat("é", 1<<20)
	installAutoFixture(t, []string{"browser", "chrome"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		switch req.Driver {
		case "browser":
			return fetch.WorkerResponse{}, noAnswer{errors.New(words)}
		case "chrome":
			return page(strings.Repeat("Rendered timetable. ", 30)), nil
		}
		return shell(), nil
	}, nil)
	var stdout, stderr bytes.Buffer
	if err := runFetchOneShot([]string{"https://example.org/x", "-auto"}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(stderr.String(), "\n"), "\n")
	if len(lines) != 5 || strings.Contains(stderr.String(), "\n"+forged) || strings.ContainsAny(stderr.String(), "\r\x1b") || len(stderr.String()) > 1500 {
		t.Fatalf("five hops are written on %d lines, %d bytes in all:\n%.1500s", len(lines), stderr.Len(), stderr.String())
	}
	if !strings.Contains(lines[2], "set aside, it gave no answer: Traceback: no page auto: fetch") || !strings.HasSuffix(lines[2], "é…") {
		t.Fatalf("the hop of the driver: %q", lines[2])
	}
	turnedDown := fetch.WorkerResponse{Outcome: fetch.OutcomeFailedConfig, Reason: fetch.ReasonInvalidRequest, Error: words}
	if said := setAside(shell(), turnedDown, errors.New("turned down")); !strings.Contains(said, "not fetched: Traceback: no page") || strings.ContainsAny(said, "\r\n\x1b") {
		t.Fatalf("a driver that turned the request down is quoted as %q", said)
	}
	installAutoFixture(t, nil, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) { return shell(), nil },
		func() (discover.Report, error) { return discover.Report{}, errors.New(words) })
	res, _, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json")
	if said := res.Hops[len(res.Hops)-1].Note; !strings.Contains(said, "probe failed: Traceback: no page") || strings.ContainsAny(said, "\r\n\x1b") {
		t.Fatalf("a probe that failed is quoted as %q", said)
	}
	short := inOneLine(strings.Repeat("é", maxQuoted))
	if short != strings.Repeat("é", maxQuoted) {
		t.Fatalf("words that fit are cut: %q", short)
	}
}

// The own driver reads a page as text. For the other shapes of a page the built-in browser is the
// first one that can answer, with -auto and in the next step a plain fetch names.
func TestOwnDriverIsLeftOutForAShapeItDoesNotRead(t *testing.T) {
	fx := installAutoFixture(t, []string{"browser", "chrome"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		if req.Driver == "chrome" {
			return page(strings.Repeat("Rendered timetable. ", 30)), nil
		}
		return shell(), nil
	}, nil)
	for shape, first := range map[string]string{"page": "browser", "": "browser", "components": "chrome", "links": "chrome"} {
		if got := browserDriversFor(shell(), shape, ""); len(got) == 0 || got[0] != first {
			t.Errorf("shape %q: drivers = %v, want %s first", shape, got, first)
		}
	}
	res, err, _ := runAutoJSON(t, "https://example.org/x", "-shape", "components", "-json")
	if err != nil || res.Next != policy.NextRender {
		t.Fatalf("err=%v next=%q, want %q", err, res.Next, policy.NextRender)
	}
	fx.fetches = nil
	res, err, _ = runAutoJSON(t, "https://example.org/x", "-auto", "-shape", "components", "-json")
	if err != nil || res.Driver != "chrome" || len(fx.fetches) != 2 {
		t.Fatalf("err=%v driver=%q fetches=%d, want the built-in browser at once", err, res.Driver, len(fx.fetches))
	}
}

// When every driver turns the request down no browser has read the page, and the decision goes on
// as it does on a machine without one: the probe, then a feed it found, or what to correct here.
func TestFetchAutoDecidesWithoutABrowserWhenNoDriverServesTheRequest(t *testing.T) {
	refuse := func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		switch req.Driver {
		case "browser":
			return fetch.WorkerResponse{}, fetch.ErrorFromResponse(fetch.WorkerResponse{
				Error: "no Chrome is installed", Outcome: fetch.OutcomeFailedConfig, Reason: fetch.ReasonNoBrowser,
			})
		case "cdp":
			return fetch.WorkerResponse{}, fetch.ErrorFromResponse(fetch.WorkerResponse{
				Error: "this driver reads pages only", Outcome: fetch.OutcomeFailedConfig, Reason: fetch.ReasonInvalidRequest,
			})
		}
		return shell(), nil
	}
	empty, _ := noRouteProbe()
	withFeed, _ := noRouteProbe()
	withFeed.Candidates = []discover.Candidate{{URL: "https://example.org/feed.xml", Kind: "feed"}}
	for _, tc := range []struct {
		name   string
		probe  discover.Report
		action string
		next   string
	}{
		{"nothing else to read", empty, policy.ActionInstallBrowser, policy.NextFixConfig},
		{"a feed", withFeed, policy.ActionAdoptFeed, policy.NextDiscoverSurface},
	} {
		fx := installAutoFixture(t, []string{"browser", "cdp"}, refuse, func() (discover.Report, error) { return tc.probe, nil })
		res, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json")
		if err != nil || res.Outcome != fetch.OutcomeIncomplete || res.Driver != "http" || res.Next != tc.next {
			t.Errorf("%s: err=%v outcome=%q driver=%q next=%q, want the plain page and %q", tc.name, err, res.Outcome, res.Driver, res.Next, tc.next)
		}
		want := "fetch:http:incomplete decide:escalate_browser_driver fetch:browser:failed_config fetch:cdp:failed_config decide:feed_count probe decide:" + tc.action
		if got := hopSteps(res.Hops); got != want {
			t.Errorf("%s: hops = %q, want %q", tc.name, got, want)
			continue
		}
		if a, b := res.Hops[2].Note, res.Hops[3].Note; !strings.Contains(a, "no Chrome is installed") || !strings.Contains(b, "this driver reads pages only") {
			t.Errorf("%s: the hops do not say why each driver was set aside: %q, %q", tc.name, a, b)
		}
		if fx.probes != 1 {
			t.Errorf("%s: probes = %d, want one", tc.name, fx.probes)
		}
	}
}

func TestFetchAutoEndsWithADriverThatFetched(t *testing.T) {
	// A driver that asked the site and got nothing better has used the one browser fetch.
	fx := installAutoFixture(t, []string{"browser", "chrome"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return shell(), nil
	}, noRouteProbe)
	res, _, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json")
	for _, req := range fx.fetches {
		if req.Driver == "chrome" {
			t.Fatalf("a second browser was started after the first one fetched: hops=%q", hopSteps(res.Hops))
		}
	}
	if len(fx.fetches) != 2 || fx.fetches[1].Driver != "browser" {
		t.Fatalf("fetches = %+v, want the plain fetch and the own driver", fx.fetches)
	}
}

// The own driver holds a page until it settles, and a wait it is given is the most it waits. The
// wait a fallback gets when the module names none is for the drivers that wait that long and read.
func TestFallbackWaitLeavesTheOwnDriverToItself(t *testing.T) {
	named, ownWait := keptPage("browser"), keptPage("browser")
	named.RenderWait = "4s"
	ownWait.RenderWait, ownWait.FallbackRenderWait = "4s", "6s"
	for _, tc := range []struct {
		driver string
		module store.Module
		want   string
	}{
		{"browser", keptPage("browser"), ""},
		{"browser", named, "4s"},
		{"browser", ownWait, "6s"},
		{"chrome", keptPage("chrome"), "2s"},
		{"cdp", keptPage("cdp"), "2s"},
		{"playwright", keptPage("playwright"), "2s"},
		{"http", named, ""},
	} {
		if got := fallbackWaitForDriver(tc.module, tc.driver); got != tc.want {
			t.Errorf("%s with render_wait %q and fallback_render_wait %q: wait = %q, want %q", tc.driver, tc.module.RenderWait, tc.module.FallbackRenderWait, got, tc.want)
		}
	}
}
