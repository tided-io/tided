package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tided-io/tided/internal/store"
)

// A page that is checked again and again keeps the date its source gives it.
func TestThePollMovesOneDateAndTheSourceTheOther(t *testing.T) {
	if os.Getenv("TIDED_CI_SKIP_LOOPBACK") == "1" {
		t.Skip("requires loopback HTTP")
	}
	t.Setenv("TIDED_HOME", t.TempDir())
	t.Setenv("TIDED_ALLOW_LOOPBACK", "1")
	const written = "Mon, 04 May 2026 08:00:00 GMT"
	var pages, unchanged atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/fares" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Last-Modified", written)
		if r.Header.Get("If-Modified-Since") == written {
			unchanged.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		pages.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("Adult 200"))
	}))
	defer srv.Close()
	m := store.Module{Project: "p", Name: "fares", Source: srv.URL + "/fares", Schedule: "1h", Shape: "page"}
	if err := store.Add(m); err != nil {
		t.Fatal(err)
	}
	check := func() StatusEntry {
		t.Helper()
		if _, err := fetchOne(m); err != nil {
			t.Fatal(err)
		}
		out, err := formatStatusJSON(m.Project)
		if err != nil {
			t.Fatal(err)
		}
		var entries []StatusEntry
		if err := json.Unmarshal(out, &entries); err != nil || len(entries) != 1 {
			t.Fatalf("%d entries, error %v", len(entries), err)
		}
		return entries[0]
	}

	first := check()
	time.Sleep(1100 * time.Millisecond) // the times are written to the second
	second := check()
	if pages.Load() != 1 || unchanged.Load() != 1 {
		t.Fatalf("the source sent the page %d times and answered 304 %d times, want once each", pages.Load(), unchanged.Load())
	}
	for _, e := range []StatusEntry{first, second} {
		if e.SourceAsOf != "2026-05-04T08:00:00Z" || e.SourceAsOfBasis != "last-modified" {
			t.Errorf("the page is dated %q by %q", e.SourceAsOf, e.SourceAsOfBasis)
		}
	}
	if second.FreshAsOf <= first.FreshAsOf {
		t.Errorf("fresh_as_of stayed at %s", second.FreshAsOf)
	}

	// A source that gives no date is listed without one.
	if err := store.Add(store.Module{Project: "q", Name: "undated", Source: srv.URL + "/fares", Schedule: "1h", Shape: "page"}); err != nil {
		t.Fatal(err)
	}
	if out, err := formatStatusJSON("q"); err != nil || strings.Contains(string(out), "source_as_of") {
		t.Errorf("a date nobody gave, error %v: %s", err, out)
	}
}

// A server that dates a page to each request says when it answered. The next 304 repeats that time,
// by itself or through the validator it was asked with, and by then it lies behind.
func TestTheTimeOfAnAnswerIsNoDate(t *testing.T) {
	if os.Getenv("TIDED_CI_SKIP_LOOPBACK") == "1" {
		t.Skip("requires loopback HTTP")
	}
	t.Setenv("TIDED_HOME", t.TempDir())
	t.Setenv("TIDED_ALLOW_LOOPBACK", "1")
	var unchanged atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/fares" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		if r.Header.Get("If-None-Match") == `"v1"` {
			unchanged.Add(1)
			w.Header().Set("Date", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)) // an hour later
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("Adult 200"))
	}))
	defer srv.Close()
	m := store.Module{Project: "p", Name: "fares", Source: srv.URL + "/fares", Schedule: "1h", Shape: "page"}
	if err := store.Add(m); err != nil {
		t.Fatal(err)
	}
	for round := range 3 {
		if _, err := fetchOne(m); err != nil {
			t.Fatal(err)
		}
		if s := store.GetState(m.Project, m.Name); s.SourceAsOfBasis != "" || !s.SourceAsOf.IsZero() {
			t.Errorf("check %d: the page is dated %v by %q", round+1, s.SourceAsOf, s.SourceAsOfBasis)
		}
	}
	if unchanged.Load() != 2 {
		t.Errorf("%d answers of 304, want 2", unchanged.Load())
	}
}
