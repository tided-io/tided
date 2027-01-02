package main

import (
	"context"
	"testing"
	"time"

	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/store"
)

// "運賃", a fare, in Shift_JIS and in UTF-8. A TIDED up to 0.1.0-rc.2 stored a page in the first as
// it came, and no read can show it.
const (
	staleText = "\x89^\x92\xc0"
	goodText  = "運賃"
)

// storeAs writes the newest version of a module the way a fetch would.
func storeAs(t *testing.T, project, name, content string) {
	t.Helper()
	files := []store.File{{Path: store.Path, Content: []byte(content), MIMEType: "text/plain"}}
	if _, err := store.PutFilesWithMeta(project, name, files, store.PutMeta{ETag: `"v1"`, LastModified: "Mon, 04 May 2026 08:00:00 GMT"}); err != nil {
		t.Fatal(err)
	}
}

func TestAPageStoredInAnotherEncodingIsAskedForInFull(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	origWorker := runFetchWorker
	t.Cleanup(func() { runFetchWorker = origWorker })
	var asked fetch.WorkerRequest
	runFetchWorker = func(_ context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		asked = req
		if req.ETag != "" {
			return fetch.WorkerResponse{FinalURL: req.Source, NotModified: true, ETag: req.ETag, LastModified: req.LastModified}, nil
		}
		return fetch.WorkerResponse{
			Files:    []fetch.WorkerFile{{Path: store.Path, Content: []byte(goodText), MIMEType: "text/plain"}},
			FinalURL: req.Source, ETag: `"v1"`, Outcome: fetch.OutcomeFetched, Status: 200,
		}, nil
	}
	for _, tc := range []struct {
		name, shape, reader, stored string
		inFull                      bool
	}{
		{"text", "page", "", staleText, true},
		{"links", "links", "", "https://example.invalid/times\t" + staleText + "\n", true},
		{"table", "raw", "csv", "price\n" + staleText + "\n", true},
		{"readable", "page", "", goodText, false},
		{"raw", "raw", "", staleText, false},
		{"picture", "page", "", "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x92\xc0", false},
	} {
		// One source by itself, and the sweep over all that are due.
		for by, check := range map[string]func(store.Module) error{
			"one":   func(m store.Module) error { _, err := fetchOne(m); return err },
			"sweep": func(m store.Module) error { return fetchDue(m.Project, true) },
		} {
			t.Run(tc.name+"/"+by, func(t *testing.T) {
				m := store.Module{Project: tc.name + "-" + by, Name: "fares", Source: "https://example.invalid/fares", Schedule: "1h", Shape: tc.shape, Reader: tc.reader}
				if err := store.Add(m); err != nil {
					t.Fatal(err)
				}
				storeAs(t, m.Project, m.Name, tc.stored)
				for round, inFull := range []bool{tc.inFull, false} {
					if err := check(m); err != nil {
						t.Fatal(err)
					}
					if got := asked.ETag == "" && asked.LastModified == ""; got != inFull {
						t.Errorf("check %d: asked in full %v, want %v", round+1, got, inFull)
					}
				}
				want := tc.stored
				if tc.inFull {
					want = goodText
				}
				if text, _, err := store.Latest(m.Project, m.Name); err != nil || string(text) != want {
					t.Errorf("stored %q, error %v, want %q", text, err, want)
				}
			})
		}
	}
}

func TestMCPFetchAsksInFullForAPageStoredInAnotherEncoding(t *testing.T) {
	r := newFetchRig(t, mcpFetchConfig{TTL: time.Minute})
	first := r.call("https://example.org/fares")
	storeAs(t, first.Project, first.Module, staleText)
	r.advance(2 * time.Minute)
	r.call("https://example.org/fares")
	if len(r.autos) != 2 || r.autos[1].ETag != "" || r.autos[1].LastModified != "" {
		t.Errorf("%d fetches, the last one with the validators %q and %q", len(r.autos), r.autos[1].ETag, r.autos[1].LastModified)
	}
}
