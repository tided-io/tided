package main

import (
	"context"
	"errors"
	"strings"
	"testing"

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
}
