package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tided-io/tided/internal/discover"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/store"
)

func TestInvalidateCommandAnd404AutoRelocationHint(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	m := store.Module{Project: "dr7", Name: "moved", Source: "https://example.invalid/old.shtml", Schedule: "24h", Shape: "page"}
	if err := store.Add(m); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("dr7", "moved", []byte("baseline\n"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if store.Stale(m, store.GetState("dr7", "moved")) {
		t.Fatalf("expected fresh baseline module")
	}

	// 1. External/CLI `tided invalidate` records causal invalidation and marks module immediately due.
	var out bytes.Buffer
	if err := invalidateCommand([]string{"moved", "-project", "dr7", "-by", "webhook:release"}, &out); err != nil {
		t.Fatalf("invalidateCommand: %v", err)
	}
	if !strings.Contains(out.String(), "event_seq=1") {
		t.Fatalf("unexpected invalidate output: %q", out.String())
	}
	st := store.GetState("dr7", "moved")
	if st.InvalidatedBy != "webhook:release" || st.EventSeq != 1 || !store.IsDue(m, st, time.Now().UTC()) {
		t.Fatalf("invalidation state mismatch: %+v", st)
	}

	// 2. When the next fetch hits HTTP 404, auto-relocation stores a read-only RelocationHint
	// without mutating m.Source on disk, and surfaces it in `tided status -json`.
	origWorker := runFetchWorker
	origReloc := runAutoRelocate
	t.Cleanup(func() {
		runFetchWorker = origWorker
		runAutoRelocate = origReloc
	})
	runFetchWorker = func(_ context.Context, _ fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return fetch.WorkerResponse{}, errors.New("https://example.invalid/old.shtml: status 404")
	}
	runAutoRelocate = func(_ context.Context, _ string) (discover.Report, error) {
		return discover.Report{
			RelocationCandidates: []discover.RelocationCandidate{
				{CandidateURL: "https://example.invalid/new.html", Score: 82, EvidenceSHA256: "abc123"},
			},
		}, nil
	}

	_ = fetchDueWithOptions(FetchOptions{Project: "dr7", Quiet: true})
	modAfter, err := store.Get("dr7", "moved")
	if err != nil || modAfter.Source != m.Source {
		t.Fatalf("404 auto-relocation must NOT mutate module source silently: %+v", modAfter)
	}
	stAfter := store.GetState("dr7", "moved")
	if stAfter.RelocationHint == nil || stAfter.RelocationHint.SuggestedURL != "https://example.invalid/new.html" || stAfter.RelocationHint.Score != 82 {
		t.Fatalf("expected RelocationHint persisted on 404, got %+v", stAfter.RelocationHint)
	}

	rawJSON, err := formatStatusJSON("dr7")
	if err != nil {
		t.Fatal(err)
	}
	var entries []StatusEntry
	if err := json.Unmarshal(rawJSON, &entries); err != nil || len(entries) != 1 {
		t.Fatalf("status JSON decode failed: %v %s", err, rawJSON)
	}
	if entries[0].RelocationHint == nil || entries[0].RelocationHint.SuggestedURL != "https://example.invalid/new.html" || entries[0].EventSeq != 1 {
		t.Fatalf("status JSON missing relocation_hint or event_seq: %+v", entries[0])
	}

	// 3. Recovery clears RelocationHint cleanly.
	if _, err := store.Put("dr7", "moved", []byte("recovered\n"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if s := store.GetState("dr7", "moved"); s.RelocationHint != nil {
		t.Fatalf("expected RelocationHint cleared on successful fetch, got %+v", s.RelocationHint)
	}
}
