package fetch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// robotsSite serves a robots.txt that disallows /private/ and counts requests by path.
func robotsSite(t *testing.T) (base string, robotsHits, pageHits *atomic.Int64) {
	t.Helper()
	if os.Getenv("TIDED_CI_SKIP_LOOPBACK") == "1" {
		t.Skip("requires loopback HTTP")
	}
	robotsHits, pageHits = &atomic.Int64{}, &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			robotsHits.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("User-agent: *\nDisallow: /private/\nCrawl-delay: 1\n"))
			return
		}
		pageHits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><body><main><p>a page with enough text to keep</p></main></body></html>"))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("TIDED_ALLOW_LOOPBACK", "1")
	return srv.URL, robotsHits, pageHits
}

// The precheck is answered by a real child of the keeper's own executable, with no stub: the
// verdict comes back over the worker wire, and the source itself is not requested.
func TestPrecheckRunsInAChildOfTheKeeper(t *testing.T) {
	base, robotsHits, pageHits := robotsSite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	check, err := CheckExternalSource(ctx, base+"/open/../docs/%7Ea", nil)
	if err != nil {
		t.Fatalf("allowed source: %v", err)
	}
	if check.URL != base+"/docs/~a" || check.Origin != base || check.Policy != "" || check.CrawlDelay != time.Second {
		t.Fatalf("allowed source: %+v", check)
	}
	_, err = CheckExternalSource(ctx, base+"/public/../private/x", nil)
	if _, reason, _, _ := ClassifyError(err); err == nil || reason != ReasonRobotsDisallow {
		t.Fatalf("disallowed source: reason=%q err=%v", reason, err)
	}
	if robotsHits.Load() != 2 || pageHits.Load() != 0 {
		t.Fatalf("robots.txt requests=%d page requests=%d, want 2 and 0", robotsHits.Load(), pageHits.Load())
	}

	// An opted-out host is answered by the keeper without a child and without a request.
	host := strings.TrimPrefix(base, "http://")
	t.Setenv(RobotsOptOutEnv, host[:strings.LastIndex(host, ":")])
	// The host is an address literal: the real resolver answers it without a lookup.
	stubLookup := lookupDispatchHost
	lookupDispatchHost = realLookupDispatchHost
	t.Cleanup(func() { lookupDispatchHost = stubLookup })
	check, err = CheckExternalSource(ctx, base+"/private/x", nil)
	if err != nil || check.Policy != RobotsPolicyOptOut || check.CrawlDelay != 0 {
		t.Fatalf("opted-out source: %+v, %v", check, err)
	}
	if robotsHits.Load() != 2 {
		t.Fatalf("opted-out source requested robots.txt: %d requests", robotsHits.Load())
	}
}

// A worker put in place of the built-in one through TIDED_WORKER_BIN is gated like an external
// driver: it starts only after the keeper's own child allowed the source, and it is given the
// URL that was checked. The variable is not a second way to skip robots.txt.
func TestReplacedWorkerIsGatedByTheKeeper(t *testing.T) {
	base, _, pageHits := robotsSite(t)
	worker, logPath := echoDriver(t)
	t.Setenv("TIDED_WORKER_BIN", worker)
	freshPacer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	_, err := RunWorker(ctx, "", WorkerRequest{Source: base + "/private/x", Shape: "page"})
	if _, reason, _, _ := ClassifyError(err); err == nil || reason != ReasonRobotsDisallow {
		t.Fatalf("disallowed source: reason=%q err=%v", reason, err)
	}
	if got := sourcesGiven(t, logPath); len(got) != 0 {
		t.Fatalf("the replaced worker was started for a disallowed source: %q", got)
	}
	_, err = RunWorker(ctx, "", WorkerRequest{Source: "https://user:pw@example.org/x", Shape: "page"})
	if class, _, _, _ := ClassifyError(err); err == nil || class != OutcomeFailedConfig {
		t.Fatalf("unparseable source: class=%q err=%v", class, err)
	}
	if got := sourcesGiven(t, logPath); len(got) != 0 {
		t.Fatalf("the replaced worker was started for an unparseable source: %q", got)
	}

	resp, err := RunWorker(ctx, "", WorkerRequest{Source: base + "/a/../open", Shape: "page"})
	if err != nil || len(resp.Files) != 1 || resp.RobotsPolicy != "" || resp.CrawlDelayMS != 1000 {
		t.Fatalf("allowed source: err=%v files=%d policy=%q crawl_delay_ms=%d", err, len(resp.Files), resp.RobotsPolicy, resp.CrawlDelayMS)
	}
	if got := sourcesGiven(t, logPath); len(got) != 1 || got[0] != base+"/open" {
		t.Fatalf("the replaced worker was given %q, want the checked URL", got)
	}
	if pageHits.Load() != 0 {
		t.Fatalf("the keeper requested the source itself %d time(s)", pageHits.Load())
	}
}

// A live pool answers prechecks on its own warm worker, so two dispatches to one origin read
// robots.txt once. A pool handed another binary does not: the keeper's own child answers.
func TestPoolPrecheckIsAnsweredByKeeperCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture driver")
	}
	base, robotsHits, _ := robotsSite(t)
	drv, logPath := echoDriver(t)
	t.Setenv("TIDED_DRIVER_GATEDEMO", drv)
	freshPacer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	pool := NewWorkerPool("", 1, 4)
	defer pool.Close()
	for _, path := range []string{"/open/a", "/open/b"} {
		if _, err := pool.Do(ctx, WorkerRequest{Source: base + path, Shape: "page", Driver: "gatedemo"}); err != nil {
			t.Fatalf("pool dispatch of %s: %v", path, err)
		}
	}
	_, err := pool.Do(ctx, WorkerRequest{Source: base + "/private/x", Shape: "page", Driver: "gatedemo"})
	if _, reason, _, _ := ClassifyError(err); err == nil || reason != ReasonRobotsDisallow {
		t.Fatalf("disallowed source through the pool: reason=%q err=%v", reason, err)
	}
	if got := sourcesGiven(t, logPath); len(got) != 2 {
		t.Fatalf("driver starts through the pool: %q, want the two allowed sources", got)
	}
	if robotsHits.Load() != 1 {
		t.Fatalf("robots.txt requests through one warm worker = %d, want 1", robotsHits.Load())
	}

	// A pool whose children are some other binary: that binary would allow everything, and it
	// is never asked.
	yes := filepath.Join(t.TempDir(), "allow-all-worker.sh")
	script := "#!/bin/sh\ncat >/dev/null\necho asked >> '" + yes + ".log'\n" +
		`printf '{"robots":{"origin":"x","allowed":true,"outcome":"explicit_allow"}}'` + "\n"
	if err := os.WriteFile(yes, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	foreign := NewWorkerPool(yes, 1, 1)
	defer foreign.Close()
	_, err = foreign.Do(ctx, WorkerRequest{Source: base + "/private/x", Shape: "page", Driver: "gatedemo"})
	if _, reason, _, _ := ClassifyError(err); err == nil || reason != ReasonRobotsDisallow {
		t.Fatalf("disallowed source through a pool of another binary: reason=%q err=%v", reason, err)
	}
	if _, statErr := os.Stat(yes + ".log"); statErr == nil {
		t.Fatal("a pool's foreign binary was asked for the robots.txt verdict")
	}
	if got := sourcesGiven(t, logPath); len(got) != 2 {
		t.Fatalf("driver started for a disallowed source: %q", got)
	}
}

// A real child answers several sources of one origin from a single robots.txt request.
func TestPrecheckChildAnswersSeveralSourcesFromOneRobotsRead(t *testing.T) {
	base, robotsHits, pageHits := robotsSite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	checks, err := checkExternalSources(ctx, []string{base + "/open/a", base + "/x/../open/b", base + "/open/c?q=1"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{base + "/open/a", base + "/open/b", base + "/open/c?q=1"} {
		if checks[i].URL != want || checks[i].CrawlDelay != time.Second || checks[i].Policy != "" {
			t.Fatalf("checks[%d] = %+v, want %s", i, checks[i], want)
		}
	}
	if robotsHits.Load() != 1 || pageHits.Load() != 0 {
		t.Fatalf("robots.txt requests=%d page requests=%d, want 1 and 0", robotsHits.Load(), pageHits.Load())
	}
	_, err = checkExternalSources(ctx, []string{base + "/open/a", base + "//private/x", base + "/open/c"}, nil, nil)
	if _, reason, _, _ := ClassifyError(err); err == nil || reason != ReasonRobotsDisallow || !strings.Contains(err.Error(), "//private/x: disallowed by robots.txt") {
		t.Fatalf("a disallowed source among allowed ones: reason=%q err=%v", reason, err)
	}
}
