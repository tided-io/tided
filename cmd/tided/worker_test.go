package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/store"
)

func TestWorkerReqAndDedupeKey(t *testing.T) {
	m := store.Module{
		Project:       "p",
		Name:          "docs",
		Source:        "https://example.invalid/docs/",
		Shape:         "pages",
		Schedule:      "1h",
		Render:        true,
		MaxPages:      25,
		HostInterval:  "500us", // sub-millisecond clamps to 1ms
		MaxConcurrent: 2,
		Include:       []string{"^/docs/"},
		Exclude:       []string{`\.pdf$`},
	}
	req := workerReqForModule(m, 65536)
	if req.Source != m.Source || req.Shape != "pages" || req.MaxBytes != 65536 || !req.Render || req.MaxPages != 25 || req.MaxConcurrent != 2 {
		t.Fatalf("unexpected WorkerRequest: %+v", req)
	}
	if req.HostIntervalMS != 1 {
		t.Fatalf("expected sub-ms HostInterval to clamp to 1ms, got %d", req.HostIntervalMS)
	}

	mPlain := m
	mPlain.Render = false
	if workerDedupeKey(m) == workerDedupeKey(mPlain) {
		t.Fatal("dedupe key must distinguish render=true from render=false")
	}

	mFewer := m
	mFewer.MaxPages = 10
	if workerDedupeKey(m) == workerDedupeKey(mFewer) {
		t.Fatal("dedupe key must distinguish different max_pages")
	}
}

func TestFetchDueCrashContainmentPreservesStoreAndSiblingModules(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture worker test runs on Unix")
	}
	t.Setenv("TIDED_HOME", t.TempDir())

	// Module 1: HTTP module with an existing good snapshot.
	webMod := store.Module{
		Project:  "iso",
		Name:     "site",
		Source:   "https://example.invalid/page",
		Schedule: "1h",
		Shape:    "page",
	}
	if err := store.Add(webMod); err != nil {
		t.Fatalf("store.Add web: %v", err)
	}
	if _, err := store.Put("iso", "site", []byte("original good content\n"), "text/plain"); err != nil {
		t.Fatalf("store.Put web: %v", err)
	}
	origSHA, _, ok := store.LatestMeta("iso", "site")
	if !ok {
		t.Fatal("missing baseline metadata")
	}

	// Module 2: local folder sibling that must still refresh even when the HTTP worker crashes.
	folderDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(folderDir, "note.md"), []byte("sibling ok\n"), 0o644); err != nil {
		t.Fatalf("write folder note: %v", err)
	}
	folderMod := store.Module{
		Project:  "iso",
		Name:     "notes",
		Source:   folderDir,
		Schedule: "1h",
		Shape:    "folder",
	}
	if err := store.Add(folderMod); err != nil {
		t.Fatalf("store.Add folder: %v", err)
	}

	crashScript := filepath.Join(t.TempDir(), "crash-worker.sh")
	if err := os.WriteFile(crashScript, []byte("#!/bin/sh\necho 'boom parser' >&2\nexit 139\n"), 0o755); err != nil {
		t.Fatalf("write crash script: %v", err)
	}
	t.Setenv("TIDED_WORKER_BIN", crashScript)
	// A worker put in place of the built-in one is gated by the keeper (DR-011). The host here
	// does not exist, so the robots.txt verdict is answered in process.
	fetch.StubPrecheck(t, func(_ context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return fetch.WorkerResponse{Robots: &fetch.RobotsVerdict{Origin: req.Source, Allowed: true, Outcome: fetch.RobotsOutcomeAbsent}}, nil
	})

	err := fetchDue("iso", true)
	if err == nil || !strings.Contains(err.Error(), "fetcher process crashed") {
		t.Fatalf("expected crash containment error, got %v", err)
	}

	afterSHA, _, ok := store.LatestMeta("iso", "site")
	if !ok || afterSHA != origSHA {
		t.Fatalf("web module snapshot mutated after worker crash: got %q want %q", afterSHA, origSHA)
	}
	if st := store.GetState("iso", "site"); len(st.Errors) == 0 || !strings.Contains(st.Errors[len(st.Errors)-1], "fetcher process crashed") {
		t.Fatalf("expected worker crash recorded in state, got %+v", st.Errors)
	}

	folderContent, _, err := store.Latest("iso", "notes")
	if err != nil || !strings.Contains(string(folderContent), "sibling ok") {
		t.Fatalf("sibling folder module did not complete after web worker crash: content=%q err=%v", string(folderContent), err)
	}
}

func TestCompiledFetchWorkerSubcommandFailClosedNoBrowser(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "tided")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/tided: %v\n%s", err, out)
	}

	// 1. Valid request with render=true and TIDED_BROWSER=none returns clean JSON WorkerResponse error.
	t.Setenv("TIDED_BROWSER", "none")
	req := fetch.WorkerRequest{
		Source: "https://example.invalid/spa",
		Shape:  "page",
		Render: true,
	}
	inBytes, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	cmd := exec.Command(bin, "fetch-worker")
	cmd.Stdin = bytes.NewReader(inBytes)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("tided fetch-worker exited non-zero on handled error: %v", err)
	}
	var resp fetch.WorkerResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatalf("decode worker response %q: %v", string(out), err)
	}
	if resp.Error != "errored: no browser" {
		t.Fatalf("expected 'errored: no browser', got %+v", resp)
	}

	// 2. Malformed JSON on stdin causes fetch-worker to exit non-zero cleanly.
	badCmd := exec.Command(bin, "fetch-worker")
	badCmd.Stdin = strings.NewReader("{bad json")
	if err := badCmd.Run(); err == nil {
		t.Fatal("expected fetch-worker to fail on malformed JSON input")
	}
}

func TestWorkerValidatorsAndFetchDue304Isolation(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())

	linkMod := store.Module{
		Project:  "cond",
		Name:     "a-existing",
		Source:   "https://example.invalid/downloads.html",
		Schedule: "24h",
		Shape:    "links",
	}
	if err := store.Add(linkMod); err != nil {
		t.Fatalf("store.Add existing: %v", err)
	}

	// Render and pages modules must never attach single-document conditional validators.
	stWithValidators := store.State{Versions: 1, ETag: `"e1"`, LastModified: "Wed, 02 Dec 2026 00:00:00 GMT"}
	renderMod := linkMod
	renderMod.Render = true
	if req := workerReqForModuleWithState(renderMod, 4096, stWithValidators); req.ETag != "" || req.LastModified != "" {
		t.Fatalf("render module should omit validators, got %+v", req)
	}
	pagesMod := linkMod
	pagesMod.Shape = "pages"
	if req := workerReqForModuleWithState(pagesMod, 4096, stWithValidators); req.ETag != "" || req.LastModified != "" {
		t.Fatalf("pages module should omit validators, got %+v", req)
	}
	if req := workerReqForModuleWithState(linkMod, 4096, store.State{Versions: 0, ETag: `"e1"`}); req.ETag != "" {
		t.Fatalf("unversioned module should omit validators, got %+v", req)
	}
	if workerDedupeKeyWithState(linkMod, store.State{}) == workerDedupeKeyWithState(linkMod, stWithValidators) {
		t.Fatal("dedupe key must separate unversioned and validated modules")
	}

	origWorker := runFetchWorker
	t.Cleanup(func() { runFetchWorker = origWorker })

	var callsMu sync.Mutex
	var calls []fetch.WorkerRequest
	runFetchWorker = func(_ context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		callsMu.Lock()
		calls = append(calls, req)
		callsMu.Unlock()
		if req.ETag == `"v1"` {
			return fetch.WorkerResponse{
				FinalURL:     req.Source,
				NotModified:  true,
				ETag:         `"v1-refreshed"`,
				LastModified: "Thu, 03 Dec 2026 00:00:00 GMT",
			}, nil
		}
		return fetch.WorkerResponse{
			Files: []fetch.WorkerFile{{
				Path:     store.Path,
				Content:  []byte("https://example.invalid/t26.zip\tTitle 26\n"),
				MIMEType: "text/plain",
			}},
			FinalURL:     req.Source,
			ContentType:  "text/plain",
			RawBytes:     41,
			ETag:         `"v1"`,
			LastModified: "Wed, 02 Dec 2026 00:00:00 GMT",
		}, nil
	}

	// 1. Initial sync fetches v1 and persists validators.
	if err := fetchDue("cond", false); err != nil {
		t.Fatalf("initial fetchDue: %v", err)
	}
	st1 := store.GetState("cond", "a-existing")
	if st1.Versions != 1 || st1.ETag != `"v1"` || st1.LastModified != "Wed, 02 Dec 2026 00:00:00 GMT" {
		t.Fatalf("unexpected state after v1: %+v", st1)
	}

	// 2. Simulate transient upstream failure -> module becomes stale even inside 24h schedule.
	store.RecordAttempt("cond", "a-existing", errors.New("status 503"))
	if !store.Stale(linkMod, store.GetState("cond", "a-existing")) {
		t.Fatal("expected errored links module to report stale=true")
	}

	// 3. Add a sibling module with the same URL and Versions==0; forced refetch must send conditional
	// headers for a-existing (receiving 304) and unconditional GET for b-fresh (receiving 200).
	freshMod := store.Module{
		Project:  "cond",
		Name:     "b-fresh",
		Source:   linkMod.Source,
		Schedule: "24h",
		Shape:    "links",
	}
	if err := store.Add(freshMod); err != nil {
		t.Fatalf("store.Add fresh: %v", err)
	}
	calls = nil
	time.Sleep(5 * time.Millisecond)
	if err := fetchDue("cond", true); err != nil {
		t.Fatalf("second fetchDue: %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("expected 2 isolated worker calls (304 vs unconditional 200), got %d: %+v", len(calls), calls)
	}
	stAfter := store.GetState("cond", "a-existing")
	if stAfter.Versions != 1 || !stAfter.ChangedSince.IsZero() || len(stAfter.Errors) != 0 || store.Stale(linkMod, stAfter) {
		t.Fatalf("expected 304 to clear error/stale without bumping version, got %+v", stAfter)
	}
	if !stAfter.FreshAsOf.After(st1.FreshAsOf) {
		t.Fatalf("expected FreshAsOf to advance on 304: before=%s after=%s", st1.FreshAsOf, stAfter.FreshAsOf)
	}
	if stAfter.ETag != `"v1-refreshed"` || stAfter.LastModified != "Thu, 03 Dec 2026 00:00:00 GMT" {
		t.Fatalf("expected refreshed validators on 304, got %+v", stAfter)
	}
	freshContent, _, err := store.Latest("cond", "b-fresh")
	if err != nil || string(freshContent) != "https://example.invalid/t26.zip\tTitle 26\n" {
		t.Fatalf("sibling unversioned module did not store 200 content: content=%q err=%v", string(freshContent), err)
	}

	// 4. Missing-baseline self-heal via fetchDue: remove versions/ on disk -> first poll hits 304,
	// fails closed, and clears stale validators; next poll sends unconditional GET and recovers.
	if err := os.RemoveAll(filepath.Join(store.Root(), "modules", "cond", "a-existing", "versions")); err != nil {
		t.Fatalf("remove versions dir: %v", err)
	}
	runFetchWorker = func(_ context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		callsMu.Lock()
		calls = append(calls, req)
		callsMu.Unlock()
		if req.ETag != "" || req.LastModified != "" {
			return fetch.WorkerResponse{
				FinalURL:     req.Source,
				NotModified:  true,
				ETag:         req.ETag,
				LastModified: req.LastModified,
			}, nil
		}
		return fetch.WorkerResponse{
			Files: []fetch.WorkerFile{{
				Path:     store.Path,
				Content:  []byte("https://example.invalid/recovered.zip\tRecovered\n"),
				MIMEType: "text/plain",
			}},
			FinalURL:     req.Source,
			ContentType:  "text/plain",
			RawBytes:     48,
			ETag:         `"v2-recovered"`,
			LastModified: "Fri, 04 Dec 2026 00:00:00 GMT",
		}, nil
	}
	calls = nil
	if err := fetchDue("cond", true); err == nil || !strings.Contains(err.Error(), "baseline") {
		t.Fatalf("expected missing-baseline 304 failure on first recovery poll, got %v", err)
	}
	stAfterMiss := store.GetState("cond", "a-existing")
	if stAfterMiss.ETag != "" || stAfterMiss.LastModified != "" {
		t.Fatalf("expected validators cleared after missing-baseline 304, got %+v", stAfterMiss)
	}
	calls = nil
	if err := fetchDue("cond", true); err != nil {
		t.Fatalf("expected second fetchDue to self-heal via unconditional GET, got %v", err)
	}
	recovered, _, err := store.Latest("cond", "a-existing")
	if err != nil || !strings.Contains(string(recovered), "recovered.zip") {
		t.Fatalf("expected recovered snapshot after self-heal, got content=%q err=%v", string(recovered), err)
	}
	stRecovered := store.GetState("cond", "a-existing")
	if store.Stale(linkMod, stRecovered) || stRecovered.ETag != `"v2-recovered"` {
		t.Fatalf("expected fresh recovered state with new ETag, got %+v", stRecovered)
	}
}
