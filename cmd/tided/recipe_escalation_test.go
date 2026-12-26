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
