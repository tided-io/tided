package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/policy"
	"github.com/tided-io/tided/internal/store"
)

func TestAdaptiveFetchRecipeEscalationAndStickyReuse(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	mod := store.Module{
		Project:            "demo",
		Name:               "js-app",
		Source:             "https://example.com/app",
		Schedule:           "1h",
		Shape:              "page",
		FallbackDrivers:    []string{"playwright", "cdp"},
		FallbackRenderWait: "1500ms",
		WaitSelector:       "#hydrated",
		MinContentBytes:    100,
	}
	if err := store.Add(mod); err != nil {
		t.Fatalf("Add: %v", err)
	}

	var mu sync.Mutex
	var seenReqs []fetch.WorkerRequest
	origWorker := runFetchWorker
	t.Cleanup(func() { runFetchWorker = origWorker })

	runFetchWorker = func(ctx context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		mu.Lock()
		seenReqs = append(seenReqs, req)
		mu.Unlock()
		switch req.Driver {
		case "", "http":
			// Thin JS shell below min_content_bytes.
			return fetch.WorkerResponse{
				Files:       []fetch.WorkerFile{{Path: store.Path, Content: []byte("Please enable JavaScript to view this app."), MIMEType: "text/plain"}},
				RawBytes:    640,
				ContentType: "text/html",
			}, nil
		case "playwright":
			// First fallback unavailable.
			return fetch.WorkerResponse{}, errors.New("errored: driver playwright not installed")
		case "cdp":
			// Second fallback succeeds with hydrated content.
			body := strings.Repeat("Hydrated market pricing and release notes. ", 5)
			return fetch.WorkerResponse{
				Files:       []fetch.WorkerFile{{Path: store.Path, Content: []byte(body), MIMEType: "text/plain"}},
				RawBytes:    len(body),
				ContentType: "text/html",
			}, nil
		default:
			return fetch.WorkerResponse{}, errors.New("unexpected driver " + req.Driver)
		}
	}

	// Pass 1: primary http -> thin shell -> tries playwright (missing) -> succeeds on cdp with 1500ms wait + #hydrated.
	if err := fetchDueWithOptions(FetchOptions{Project: "demo", Force: true, Concurrency: 1}); err != nil {
		t.Fatalf("pass 1 fetchDue: %v", err)
	}
	st := store.GetState("demo", "js-app")
	if st.Recipe == nil {
		t.Fatalf("expected persisted FetchRecipe after escalation")
	}
	if st.Recipe.Driver != "cdp" || !st.Recipe.RequiresJS || st.Recipe.RenderWait != "1500ms" || st.Recipe.WaitSelector != "#hydrated" {
		t.Fatalf("unexpected learned recipe: %+v", st.Recipe)
	}
	if st.Recipe.EscalatedFrom != "http:below_min_bytes" || st.Recipe.Criteria.Origin != "escalated_retry" || st.Recipe.Criteria.ConsecutiveOK != 1 {
		t.Fatalf("unexpected recipe criteria: %+v", st.Recipe)
	}
	if len(seenReqs) != 3 {
		t.Fatalf("expected 3 attempts on pass 1 (http -> playwright -> cdp), got %d", len(seenReqs))
	}
	if seenReqs[2].RenderWaitMS != 1500 || seenReqs[2].WaitSelector != "#hydrated" {
		t.Fatalf("expected fallback wait=1500ms and selector=#hydrated, got %+v", seenReqs[2])
	}

	// Pass 2: sticky learned recipe jumps DIRECTLY to cdp without wasting http or playwright!
	seenReqs = nil
	if err := fetchDueWithOptions(FetchOptions{Project: "demo", Force: true, Concurrency: 1}); err != nil {
		t.Fatalf("pass 2 fetchDue: %v", err)
	}
	if len(seenReqs) != 1 {
		t.Fatalf("expected sticky reuse to execute exactly 1 request on pass 2, got %d: %+v", len(seenReqs), seenReqs)
	}
	if seenReqs[0].Driver != "cdp" || seenReqs[0].RenderWaitMS != 1500 || seenReqs[0].WaitSelector != "#hydrated" {
		t.Fatalf("pass 2 did not reuse learned recipe: %+v", seenReqs[0])
	}
	st = store.GetState("demo", "js-app")
	if st.Recipe.Criteria.ConsecutiveOK != 2 || st.Recipe.EscalatedFrom != "http:below_min_bytes" {
		t.Fatalf("expected ConsecutiveOK=2 and preserved EscalatedFrom, got %+v", st.Recipe)
	}

	// Verify Graphula feature export reflects the learned recipe honestly.
	row := policy.ExtractModule(mod)
	if row.Circumstances["recipe_driver"] != "cdp" || row.Circumstances["recipe_requires_js"] != "true" || row.Circumstances["recipe_escalated"] != "true" {
		t.Fatalf("unexpected policy circumstances: %+v", row.Circumstances)
	}
	if row.Params["recipe_render_wait_ms"] == nil || *row.Params["recipe_render_wait_ms"] != "1500" {
		t.Fatalf("unexpected recipe_render_wait_ms: %v", row.Params["recipe_render_wait_ms"])
	}

	// Verify `tided recipe show -json`, `set`, and `reset`.
	var showBuf bytes.Buffer
	if err := recipeCommand([]string{"show", "-project", "demo", "-json"}, &showBuf); err != nil {
		t.Fatalf("recipe show: %v", err)
	}
	var entries []recipeEntry
	if err := json.Unmarshal(showBuf.Bytes(), &entries); err != nil || len(entries) != 1 || entries[0].Recipe == nil || entries[0].Recipe.Driver != "cdp" {
		t.Fatalf("unexpected recipe show json: %v %s", err, showBuf.String())
	}

	var setBuf bytes.Buffer
	if err := recipeCommand([]string{"set", "js-app", "-project", "demo", "-driver", "playwright", "-render-wait", "3s", "-wait-selector", "main"}, &setBuf); err != nil {
		t.Fatalf("recipe set: %v", err)
	}
	st = store.GetState("demo", "js-app")
	if st.Recipe == nil || st.Recipe.Driver != "playwright" || st.Recipe.RenderWait != "3s" || st.Recipe.Criteria.Origin != "manual" {
		t.Fatalf("unexpected recipe after set: %+v", st.Recipe)
	}

	var resetBuf bytes.Buffer
	if err := recipeCommand([]string{"reset", "js-app", "-project", "demo"}, &resetBuf); err != nil {
		t.Fatalf("recipe reset: %v", err)
	}
	if got := store.GetState("demo", "js-app").Recipe; got != nil {
		t.Fatalf("expected nil recipe after reset, got %+v", got)
	}
}

func TestRecipeDoesNotEscalateOn404OrRobots(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	mod := store.Module{
		Project:         "demo",
		Name:            "dead",
		Source:          "https://example.com/gone",
		Schedule:        "1h",
		Shape:           "page",
		FallbackDrivers: []string{"cdp"},
	}
	if err := store.Add(mod); err != nil {
		t.Fatalf("Add: %v", err)
	}
	attempts := 0
	origWorker := runFetchWorker
	t.Cleanup(func() { runFetchWorker = origWorker })
	runFetchWorker = func(ctx context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		attempts++
		return fetch.WorkerResponse{}, errors.New("HTTP 404 Not Found")
	}
	_ = fetchDueWithOptions(FetchOptions{Project: "demo", Force: true, Concurrency: 1})
	if attempts != 1 {
		t.Fatalf("404 must not escalate to browser fallback; got %d attempts", attempts)
	}
}
