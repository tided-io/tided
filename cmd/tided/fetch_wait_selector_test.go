package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/policy"
)

func TestFetchAutoWithAnElementToWaitForLeavesOutTheBuiltInBrowser(t *testing.T) {
	fx := installAutoFixture(t, []string{"chrome", "cdp"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		if req.Driver == "cdp" {
			return page(strings.Repeat("Rendered timetable. ", 30)), nil
		}
		return shell(), nil
	}, nil)
	res, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-wait-selector", "#timetable", "-json")
	if err != nil || res.Outcome != fetch.OutcomeFetched || res.Driver != "cdp" {
		t.Fatalf("err=%v driver=%q outcome=%q, want the page from the driver that can wait", err, res.Driver, res.Outcome)
	}
	if len(fx.fetches) != 2 || fx.fetches[1].Driver != "cdp" || fx.fetches[1].WaitSelector != "#timetable" {
		t.Fatalf("fetches = %+v, want the plain fetch and then cdp with the selector", fx.fetches)
	}
	if res.Hops[0].Note != "" {
		t.Fatalf("a driver waited for the element, and the plain fetch says %q", res.Hops[0].Note)
	}

	// With only the built-in browser installed there is no driver that can wait, and none is started.
	fx = installAutoFixture(t, []string{"chrome"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return shell(), nil
	}, noRouteProbe)
	res, _, _ = runAutoJSON(t, "https://example.org/x", "-auto", "-wait-selector", "#timetable", "-json")
	if res.Outcome != fetch.OutcomeIncomplete || res.Reason != fetch.ReasonThinShell {
		t.Fatalf("outcome=%q reason=%q, want the shell reported as it is", res.Outcome, res.Reason)
	}
	for _, req := range fx.fetches {
		if req.Driver == "chrome" || req.Render {
			t.Fatalf("the built-in browser was started for a fetch that names an element to wait for: %+v", fx.fetches)
		}
	}
	if note := res.Hops[0].Note; !strings.Contains(note, "not waited for #timetable") {
		t.Fatalf("nothing says that the element was not waited for: %+v", res.Hops[0])
	}

	// The same with a driver that can wait and does not start: nothing has waited.
	installAutoFixture(t, []string{"cdp"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		if req.Driver == "cdp" {
			return fetch.WorkerResponse{}, fetch.ErrorFromResponse(fetch.WorkerResponse{Error: "no interpreter", Outcome: fetch.OutcomeFailedConfig, Reason: fetch.ReasonDriverMissing})
		}
		return shell(), nil
	}, noRouteProbe)
	res, _, _ = runAutoJSON(t, "https://example.org/x", "-auto", "-wait-selector", "#timetable", "-json")
	if note := res.Hops[0].Note; !strings.Contains(note, "not waited for #timetable") {
		t.Fatalf("the one driver that can wait did not start, and the plain fetch says %q", note)
	}
}

// A page the plain fetch reads needs no browser, so nothing waits for the element: the answer
// says so, as data and on the terminal.
func TestFetchAutoSaysThatNothingWaitedForTheElement(t *testing.T) {
	fx := installAutoFixture(t, []string{"browser", "chrome"}, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return page("A full page of kept text."), nil
	}, nil)
	res, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-wait-selector", " #timetable ", "-json")
	if err != nil || res.Next != policy.NextDone || len(fx.fetches) != 1 || !strings.HasPrefix(res.Hops[0].Note, "not waited for #timetable: ") {
		t.Fatalf("err=%v next=%q fetches=%d hop=%+v, want one plain fetch and the note", err, res.Next, len(fx.fetches), res.Hops[0])
	}
	var stdout, stderr bytes.Buffer
	if err := runFetchOneShot([]string{"https://example.org/x", "-auto", "-wait-selector", "#timetable"}, &stdout, &stderr); err != nil || !strings.Contains(stderr.String(), "not waited for #timetable: ") {
		t.Fatalf("err=%v stderr=%q, want the note on the terminal", err, stderr.String())
	}
	res, _, _ = runAutoJSON(t, "https://example.org/x", "-auto", "-json")
	if res.Hops[0].Note != "" {
		t.Fatalf("a fetch that names no element says %q", res.Hops[0].Note)
	}
}

func TestFetchRefusesAnElementToWaitForThatNoDriverWouldHonour(t *testing.T) {
	for _, args := range [][]string{
		{"https://example.org/x", "-wait-selector", "#timetable", "-json"},
		{"https://example.org/x", "-driver", "chrome", "-wait-selector", "#timetable", "-json"},
		{"https://example.org/x", "-render", "-wait-selector", "#timetable", "-json"},
	} {
		fx := installAutoFixture(t, []string{"chrome", "cdp"}, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
			return page("A full page of kept text."), nil
		}, nil)
		res, err, _ := runAutoJSON(t, args...)
		if err == nil || res.Outcome != fetch.OutcomeFailedConfig || res.Reason != fetch.ReasonInvalidRequest || res.Next != policy.NextFixConfig {
			t.Errorf("%v: err=%v outcome=%q reason=%q next=%q, want failed_config invalid_request fix_config", args, err, res.Outcome, res.Reason, res.Next)
		}
		if !strings.Contains(res.Error, "-wait-selector") || !strings.Contains(res.Error, "-driver browser") {
			t.Errorf("%v: error %q does not say what to use", args, res.Error)
		}
		if len(fx.fetches) != 0 {
			t.Errorf("%v: %d request(s) were made for a refused command", args, len(fx.fetches))
		}
	}

	// An external driver gets the selector.
	fx := installAutoFixture(t, []string{"chrome", "cdp"}, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return page("A full page of kept text."), nil
	}, nil)
	res, err, _ := runAutoJSON(t, "https://example.org/x", "-driver", "cdp", "-wait-selector", " #timetable ", "-json")
	if err != nil || res.Outcome != fetch.OutcomeFetched || len(fx.fetches) != 1 || fx.fetches[0].WaitSelector != "#timetable" {
		t.Fatalf("err=%v outcome=%q fetches=%+v, want one fetch that carries the selector", err, res.Outcome, fx.fetches)
	}
	// White space names no element, and nothing is refused or left out for it.
	res, err, _ = runAutoJSON(t, "https://example.org/x", "-wait-selector", " ", "-json")
	if err != nil || res.Outcome != fetch.OutcomeFetched {
		t.Fatalf("a blank selector: err=%v outcome=%q, want the page", err, res.Outcome)
	}
}
