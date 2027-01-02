package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/store"
)

// escalationRun runs the kept-module fetch with a stubbed primary and fallback worker and
// records which fallback drivers were started.
type escalationRun struct {
	started []string
	fx      *autoFixture
}

func runEscalation(t *testing.T, mod store.Module, st store.State, maxBytes int,
	primary func() (fetch.WorkerResponse, error), fallback func(driver string) (fetch.WorkerResponse, error),
) (fetch.WorkerResponse, *store.FetchRecipe, error, *escalationRun) {
	t.Helper()
	run := &escalationRun{fx: installAutoFixture(t, nil, nil, nil)}
	resp, recipe, err := runFetchWithRecipeEscalation(context.Background(), mod, st, maxBytes,
		func(context.Context, fetch.WorkerRequest) (fetch.WorkerResponse, error) { return primary() },
		func(_ context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
			run.started = append(run.started, driverLabel(req))
			return fallback(driverLabel(req))
		})
	return resp, recipe, err, run
}

func keptPage(fallbacks ...string) store.Module {
	return store.Module{Project: "demo", Name: "m", Source: "https://example.org/x", Schedule: "1h", Shape: "page", FallbackDrivers: fallbacks}
}

func reasonOf(err error) string {
	_, reason, _, _ := fetch.ClassifyError(err)
	return reason
}

// After a refusal a fallback has to show it was served the page. The built-in driver reports no
// status, so it is not started; a driver that reports one is adopted on a 2xx alone.
func TestRecipeEscalationAfterAFailureNeedsAStatusOfItsOwn(t *testing.T) {
	forbidden := func() (fetch.WorkerResponse, error) { return refusal(403) }
	denied := func(status int) func(string) (fetch.WorkerResponse, error) {
		return func(string) (fetch.WorkerResponse, error) {
			r := page("Access denied. You do not have permission to view this page.")
			r.Status = status
			return r, nil
		}
	}

	_, recipe, err, run := runEscalation(t, keptPage("chrome"), store.State{}, 0, forbidden, denied(0))
	if reasonOf(err) != fetch.ReasonForbidden || recipe != nil || len(run.started) != 0 {
		t.Fatalf("built-in fallback after a 403: err=%v recipe=%+v started=%v, want the refusal and no browser start", err, recipe, run.started)
	}

	for _, status := range []int{0, 403, 500} {
		_, recipe, err, run = runEscalation(t, keptPage("chrome", "cdp"), store.State{}, 0, forbidden, denied(status))
		if reasonOf(err) != fetch.ReasonForbidden || recipe != nil || strings.Join(run.started, ",") != "cdp" {
			t.Fatalf("fallback result with status %d after a 403: err=%v recipe=%+v started=%v", status, err, recipe, run.started)
		}
	}

	resp, recipe, err, run := runEscalation(t, keptPage("chrome", "cdp"), store.State{}, 0, forbidden, func(string) (fetch.WorkerResponse, error) {
		return page("The page, served to the browser."), nil
	})
	if err != nil || indexContentBytes(resp) == 0 || recipe == nil || recipe.Driver != "cdp" || recipe.Criteria.Origin != "escalated_retry" || recipe.EscalatedFrom != "http:forbidden" {
		t.Fatalf("fallback with its own 200 after a 403: err=%v recipe=%+v", err, recipe)
	}
	if strings.Join(run.started, ",") != "cdp" {
		t.Fatalf("started = %v", run.started)
	}

	// A primary driver that could not run says nothing about the source: any fallback may stand in.
	mod := keptPage("chrome")
	mod.Driver = "cdp"
	missing := func() (fetch.WorkerResponse, error) {
		return fetch.WorkerResponse{}, fetch.ErrorFromResponse(fetch.WorkerResponse{Error: "driver cdp is not installed", Outcome: fetch.OutcomeFailedConfig, Reason: fetch.ReasonDriverMissing})
	}
	_, recipe, err, run = runEscalation(t, mod, store.State{}, 0, missing, denied(0))
	if err != nil || recipe == nil || recipe.Driver != "chrome" || strings.Join(run.started, ",") != "chrome" {
		t.Fatalf("fallback for a driver that is not installed: err=%v recipe=%+v started=%v", err, recipe, run.started)
	}
}

// A driver that cannot run here says nothing about the source: another one reads the page this
// time, and the next fetch starts with the driver again, be it the module's own, a learned or a
// pinned one.
func TestRecipeGoesBackToADriverThatCouldNotRun(t *testing.T) {
	standIn := func(driver string) (fetch.WorkerResponse, error) {
		if driver == "http" {
			return shell(), nil
		}
		return page("Read by the driver that stood in."), nil
	}
	for _, reason := range []string{fetch.ReasonDriverMissing, fetch.ReasonNoBrowser} {
		cannotRun := func() (fetch.WorkerResponse, error) {
			return fetch.WorkerResponse{}, fetch.ErrorFromResponse(fetch.WorkerResponse{Error: "cannot run here", Outcome: fetch.OutcomeFailedConfig, Reason: reason})
		}
		own := keptPage("chrome")
		own.Driver = "cdp"
		resp, recipe, err, _ := runEscalation(t, own, store.State{}, 0, cannotRun, standIn)
		if err != nil || indexContentBytes(resp) == 0 || recipe == nil || recipe.Driver != "chrome" || recipe.EscalatedFrom != "cdp:"+reason {
			t.Fatalf("%s: err=%v recipe=%+v, want the page and a record of what stood in for cdp", reason, err, recipe)
		}
		if next, remembered := effectiveModuleForFetch(own, store.State{Recipe: recipe}); remembered || next.Driver != "cdp" {
			t.Errorf("%s: the next fetch starts with %q, want the module's own driver", reason, next.Driver)
		}
		// A learned or pinned driver keeps its place. The module's own driver was passed over for
		// it, so it is asked when nothing else can read the page.
		for _, origin := range []string{"escalated_retry", "manual"} {
			before := store.State{Recipe: &store.FetchRecipe{Driver: "cdp", EscalatedFrom: "http:thin_spa_shell", Criteria: store.FetchSuccessCriteria{Origin: origin}}}
			resp, recipe, err, run := runEscalation(t, keptPage("chrome"), before, 0, cannotRun, standIn)
			if err != nil || indexContentBytes(resp) == 0 || recipe != nil || strings.Join(run.started, ",") != "chrome" {
				t.Errorf("%s, a driver from %s: err=%v recipe=%+v started=%v, want the page from one browser and the driver left as it was", reason, origin, err, recipe, run.started)
			}
			resp, recipe, err, run = runEscalation(t, keptPage(), before, 0, cannotRun, func(string) (fetch.WorkerResponse, error) {
				return page("A page that needs no browser any more."), nil
			})
			if err != nil || indexContentBytes(resp) == 0 || recipe != nil || strings.Join(run.started, ",") != "http" {
				t.Errorf("%s, a driver from %s and no fallback: err=%v recipe=%+v started=%v, want the page from the module's own driver", reason, origin, err, recipe, run.started)
			}
		}
		// The driver that stood in can be pinned, and is then used.
		recipe.Criteria.Origin = "manual"
		if next, remembered := effectiveModuleForFetch(own, store.State{Recipe: recipe}); !remembered || next.Driver != "chrome" {
			t.Errorf("%s: the next fetch starts with %q, want the pinned driver", reason, next.Driver)
		}
	}

	// A learned driver that ran and failed says something about the page: the module's own driver
	// is the first to be asked again, and what reads the page is learned.
	learned := store.State{Recipe: &store.FetchRecipe{Driver: "cdp", EscalatedFrom: "http:thin_spa_shell", Criteria: store.FetchSuccessCriteria{Origin: "escalated_retry"}}}
	_, recipe, err, run := runEscalation(t, keptPage("chrome"), learned, 0, func() (fetch.WorkerResponse, error) {
		return fetch.WorkerResponse{}, fetch.ErrorFromResponse(fetch.WorkerResponse{Error: "the browser ended", Outcome: fetch.OutcomeFailedRetryable, Reason: fetch.ReasonRenderFailed})
	}, standIn)
	if err != nil || recipe == nil || recipe.Driver != "chrome" || recipe.EscalatedFrom != "cdp:render_failed" || strings.Join(run.started, ",") != "http,chrome" {
		t.Fatalf("a learned driver that failed: err=%v recipe=%+v started=%v", err, recipe, run.started)
	}
	if next, remembered := effectiveModuleForFetch(keptPage("chrome"), store.State{Recipe: recipe}); !remembered || next.Driver != "chrome" {
		t.Errorf("after a learned driver failed the next fetch starts with %q, want the one that read the page", next.Driver)
	}
}

// The keeper's own byte ceiling is a typed local limit: no driver changes it.
func TestRecipeEscalationLeavesALocalLimitAlone(t *testing.T) {
	fallback := func(string) (fetch.WorkerResponse, error) { return page(strings.Repeat("Rendered. ", 40)), nil }
	big := func() (fetch.WorkerResponse, error) {
		r := page(strings.Repeat("x", 2048))
		r.RawBytes = 2048
		return r, nil
	}
	_, recipe, err, run := runEscalation(t, keptPage("cdp"), store.State{}, 1024, big, fallback)
	class, reason, _, _ := fetch.ClassifyError(err)
	if class != fetch.OutcomeFailedConfig || reason != fetch.ReasonTooLarge || recipe != nil || len(run.started) != 0 {
		t.Fatalf("over the ceiling: class=%q reason=%q recipe=%+v started=%v", class, reason, recipe, run.started)
	}
	var fe *fetch.FetchError
	if !errors.As(err, &fe) || !strings.Contains(err.Error(), "exceeds bytes_per_fetch limit (1024 bytes)") {
		t.Fatalf("over the ceiling: err = %v", err)
	}

	// Text that came in an older encoding takes more bytes in UTF-8. The ceiling is for what came.
	for _, tc := range []struct {
		letters, received int
		over              bool
	}{{500, 1000, false}, {500, 1100, true}, {1100, 0, true}} {
		_, _, err, _ := runEscalation(t, keptPage("cdp"), store.State{}, 1024, func() (fetch.WorkerResponse, error) {
			r := page(strings.Repeat("運", tc.letters))
			r.RawBytes = tc.received
			return r, nil
		}, fallback)
		if (err != nil) != tc.over {
			t.Errorf("%d letters in %d bytes received: err = %v, want one: %v", tc.letters, tc.received, err, tc.over)
		}
	}
}

// A source that asked for a wait is left to the schedule: a second driver now is no wait.
func TestRecipeEscalationLeavesAStatedWaitAlone(t *testing.T) {
	fallback := func(string) (fetch.WorkerResponse, error) { return page(strings.Repeat("Rendered. ", 40)), nil }
	for _, status := range []int{429, 425} {
		_, _, err, run := runEscalation(t, keptPage("cdp"), store.State{}, 0, func() (fetch.WorkerResponse, error) { return refusal(status) }, fallback)
		if err == nil || len(run.started) != 0 {
			t.Fatalf("status %d: err=%v started=%v, want the failure and no fallback", status, err, run.started)
		}
	}
}

// A short page that carries a script looks like a shell to the plain fetch. Once a browser has
// read the same text, later fetches of that page start no browser.
func TestRecipeRemembersAPageThatRendersTheSame(t *testing.T) {
	plain := func() (fetch.WorkerResponse, error) { return shortPage("Opening hours: nine to five."), nil }
	same := func(string) (fetch.WorkerResponse, error) {
		r := page("Opening hours: nine to five.\n")
		r.Status = 0
		return r, nil
	}
	resp, recipe, err, run := runEscalation(t, keptPage("chrome"), store.State{}, 0, plain, same)
	if err != nil || recipe == nil || recipe.Driver != "http" || recipe.Criteria.Origin != originRenderChecked || len(run.started) != 1 {
		t.Fatalf("first fetch: err=%v recipe=%+v started=%v", err, recipe, run.started)
	}
	if got, _ := indexContent(resp); string(got) != "Opening hours: nine to five." {
		t.Fatalf("first fetch kept %q, want the plain fetch's page", got)
	}

	// The next fetch reads the same page: no browser.
	st := store.State{Recipe: recipe}
	_, again, err, run := runEscalation(t, keptPage("chrome"), st, 0, plain, same)
	if err != nil || len(run.started) != 0 || again == nil || again.Criteria.Origin != originRenderChecked {
		t.Fatalf("second fetch: err=%v recipe=%+v started=%v, want no browser start", err, again, run.started)
	}

	// The page changed size: it is checked once more.
	changed := func() (fetch.WorkerResponse, error) { return shortPage("Closed today."), nil }
	_, _, err, run = runEscalation(t, keptPage("chrome"), st, 0, changed, func(string) (fetch.WorkerResponse, error) {
		return page(strings.Repeat("Rendered timetable row. ", 30)), nil
	})
	if err != nil || len(run.started) != 1 {
		t.Fatalf("changed page: err=%v started=%v, want one browser start", err, run.started)
	}

	// A render that reads differently and no longer is not that evidence.
	_, recipe, err, _ = runEscalation(t, keptPage("chrome"), store.State{}, 0, plain, func(string) (fetch.WorkerResponse, error) {
		return page("Loading"), nil
	})
	if err != nil || recipe == nil || recipe.Criteria.Origin == originRenderChecked {
		t.Fatalf("unsettled render: err=%v recipe=%+v", err, recipe)
	}
}

func TestRecipeEscalationKeepsTheOriginInterval(t *testing.T) {
	plain := func() (fetch.WorkerResponse, error) {
		r := shell()
		r.CrawlDelayMS = 3000
		return r, nil
	}
	rendered := func(string) (fetch.WorkerResponse, error) { return page(strings.Repeat("Rendered. ", 40)), nil }
	_, _, err, run := runEscalation(t, keptPage("cdp"), store.State{}, 0, plain, rendered)
	if err != nil || len(run.fx.waits) != 1 || run.fx.waits[0] != 3*time.Second {
		t.Fatalf("crawl-delay 3s: err=%v waits=%v, want one wait of 3s before the fallback", err, run.fx.waits)
	}
	_, _, err, run = runEscalation(t, keptPage("cdp"), store.State{}, 0, func() (fetch.WorkerResponse, error) { return shell(), nil }, rendered)
	if err != nil || len(run.fx.waits) != 1 || run.fx.waits[0] != fetch.DefaultMinInterval {
		t.Fatalf("default interval: err=%v waits=%v", err, run.fx.waits)
	}
}
