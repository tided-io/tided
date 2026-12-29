package main

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tided-io/tided/internal/discover"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/mcpserver"
	"github.com/tided-io/tided/internal/policy"
)

// comeBack is a refusal that names a time to come back.
func comeBack(status, seconds int, crawlDelay time.Duration) (fetch.WorkerResponse, error) {
	class, reason := fetch.StatusClass(status)
	return fetch.WorkerResponse{CrawlDelayMS: crawlDelay.Milliseconds()}, fetch.ErrorFromResponse(fetch.WorkerResponse{
		Error: "https://example.org/x: refused", Outcome: class, Reason: reason, Status: status, RetryAfterS: seconds,
	})
}

// noFeeds is the probe of a site that lists neither a feed nor a sitemap.
func noFeeds() (discover.Report, error) {
	return discover.Report{Robots: discover.RobotsSummary{Outcome: fetch.RobotsOutcomeAbsent, Allowed: true}}, nil
}

func TestFetchAutoAsksOnceMoreAfterAShortPause(t *testing.T) {
	const s = time.Second
	for _, tc := range []struct {
		name            string
		status, seconds int
		crawlDelay      time.Duration
		pause           time.Duration // 0: the source is not asked again
	}{
		{"a rate limit", 429, 3, 0, 3 * s},
		{"a source that is down for a moment", 503, 2, 0, 2 * s},
		{"the longest pause", 429, 10, 0, 10 * s},
		{"a longer pause", 429, 11, 0, 0},
		{"no time named", 429, 0, 0, 0},
		{"a longer Crawl-delay", 429, 3, 8 * s, 8 * s},
		{"a Crawl-delay past the limit", 429, 3, 12 * s, 0},
		{"a refusal for good", 403, 3, 0, 0},
	} {
		asked := 0
		fx := installAutoFixture(t, nil, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
			if asked++; asked == 1 {
				return comeBack(tc.status, tc.seconds, tc.crawlDelay)
			}
			return page("The berth list, with a line for each boat and its place at the quay."), nil
		}, noFeeds)
		res, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json")
		if tc.pause == 0 {
			if err == nil || asked != 1 || res.Outcome == fetch.OutcomeFetched || res.RetryAfterS != tc.seconds {
				t.Errorf("%s: err=%v asked=%d result=%+v, want the first answer", tc.name, err, asked, res)
			}
			continue
		}
		if err != nil || asked != 2 || res.Outcome != fetch.OutcomeFetched || res.Next != policy.NextDone || res.RetryAfterS != 0 {
			t.Errorf("%s: err=%v asked=%d result=%+v, want the page", tc.name, err, asked, res)
			continue
		}
		if !slices.Equal(fx.waits, []time.Duration{tc.pause}) || hopSteps(res.Hops) != "fetch:http:failed_retryable fetch:http:fetched" {
			t.Errorf("%s: waits=%v hops=%q", tc.name, fx.waits, hopSteps(res.Hops))
		}
		if res.Hops[0].Note != "asked again after "+tc.pause.String() || res.Hops[1].Note != "" {
			t.Errorf("%s: notes %q and %q", tc.name, res.Hops[0].Note, res.Hops[1].Note)
		}
	}
}

func TestFetchAutoTakesTheSecondRefusalAsTheAnswer(t *testing.T) {
	seconds := 5
	fx := installAutoFixture(t, []string{"cdp"}, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		seconds--
		return comeBack(429, seconds, 0)
	}, nil)
	res, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json")
	if err == nil || res.RetryAfterS != 3 || res.Status != 429 || res.Next != policy.NextWait || len(fx.fetches) != 2 {
		t.Fatalf("err=%v fetches=%d result=%+v", err, len(fx.fetches), res)
	}
	if hopSteps(res.Hops) != "fetch:http:failed_retryable fetch:http:failed_retryable decide:backoff_retry" {
		t.Fatalf("hops=%q", hopSteps(res.Hops))
	}
	var refusal *fetch.FetchError
	if !errors.As(err, &refusal) || refusal.RetryAfterS != 3 {
		t.Fatalf("err=%#v, want the second refusal", err)
	}

	// Without -json the pause is told on stderr.
	seconds = 5
	var stdout, stderr bytes.Buffer
	if err := runFetchOneShot([]string{"https://example.org/x", "-auto"}, &stdout, &stderr); err == nil {
		t.Fatal("expected the fetch error")
	}
	const first, second = "auto: fetch http -> failed_retryable (rate_limited) status=429, asked again after 4s\n", "auto: fetch http -> failed_retryable (rate_limited) status=429\n"
	if !strings.Contains(stderr.String(), first+second) {
		t.Fatalf("stderr=%q", stderr.String())
	}
}

func TestFetchAutoGoesOnFromTheSecondAnswer(t *testing.T) {
	answers := func() func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		asked := 0
		return func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
			asked++
			switch {
			case req.Driver != "":
				return page("The berth list, with a line for each boat and its place at the quay."), nil
			case asked == 1:
				return comeBack(429, 3, 0)
			}
			return shell(), nil
		}
	}
	fx := installAutoFixture(t, []string{"cdp"}, answers(), nil)
	res, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json", "-wait-selector", "#berths")
	if err != nil || res.Driver != "cdp" || hopSteps(res.Hops) != "fetch:http:failed_retryable fetch:http:incomplete decide:escalate_browser_driver fetch:cdp:fetched decide:adopt_page" {
		t.Fatalf("err=%v driver=%q hops=%q", err, res.Driver, hopSteps(res.Hops))
	}
	// The pause was for the one request it was named for, and the browser waited for the element.
	if !slices.Equal(fx.waits, []time.Duration{3 * time.Second, fetch.DefaultMinInterval}) || res.Hops[0].Note != "asked again after 3s" || res.Hops[1].Note != "" {
		t.Fatalf("waits=%v notes=%q, %q", fx.waits, res.Hops[0].Note, res.Hops[1].Note)
	}

	installAutoFixture(t, nil, answers(), noFeeds)
	res, _, _ = runAutoJSON(t, "https://example.org/x", "-auto", "-json", "-wait-selector", "#berths")
	if res.Hops[0].Note != "asked again after 3s" || !strings.HasPrefix(res.Hops[1].Note, "not waited for #berths") {
		t.Fatalf("no browser: notes=%q, %q", res.Hops[0].Note, res.Hops[1].Note)
	}
}

func TestFetchAutoThatEndsInThePauseKeepsTheAnswer(t *testing.T) {
	fx := installAutoFixture(t, nil, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return comeBack(429, 3, 0)
	}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	autoSleep = func(ctx context.Context, _ time.Duration) error {
		cancel()
		return ctx.Err()
	}
	// A graph the operator named cannot be asked either once the run has ended.
	for _, graph := range []string{"", "no-such-graph.json"} {
		fx.fetches = nil
		res, err := runFetchAuto(ctx, fetch.WorkerRequest{Source: "https://example.org/x", Shape: "page"}, graph)
		if err == nil || res.Reason != fetch.ReasonRateLimited || res.RetryAfterS != 3 || res.Next != policy.NextWait || len(fx.fetches) != 1 || res.Hops[0].Note != "" {
			t.Fatalf("graph %q: err=%v fetches=%d result=%+v", graph, err, len(fx.fetches), res)
		}
	}
}

func TestMCPFetchWithAHostListThatEndsInThePauseKeepsTheAnswer(t *testing.T) {
	for ends, asked := range map[string]int{"in the pause": 1, "in the second request": 2} {
		rig := newFetchRig(t, mcpFetchConfig{Allow: "example.org"})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rig.f.sleep = func(ctx context.Context, _ time.Duration) error {
			if ends == "in the pause" {
				cancel()
			}
			return ctx.Err()
		}
		rig.answer = func(fetch.WorkerRequest) (fetchResult, error) {
			if rig.fetches() == 2 {
				cancel()
				return fetchResult{}, ctx.Err()
			}
			resp, err := comeBack(429, 3, 0)
			return fetchResult{WorkerResponse: resp}, err
		}
		ans := rig.f.fetch(ctx, mcpserver.FetchRequest{URL: "https://example.org/x", Harness: "agent"})
		if rig.fetches() != asked || ans.Facts.Reason != fetch.ReasonRateLimited || ans.Facts.RetryAfterS != 3 || ans.Facts.Next != policy.NextWait {
			t.Errorf("a call that ends %s: fetches=%d facts=%+v, want %d and the first answer", ends, rig.fetches(), ans.Facts, asked)
		}
	}
}

func TestMCPFetchWithAHostListAsksOnceMoreAfterAShortPause(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second int // the pause each answer names; 0 is a page
		asked         int
		outcome, next string
		retryAfter    int
	}{
		{"a page at the second request", 3, 0, 2, fetch.OutcomeFetched, policy.NextDone, 0},
		{"refused twice", 3, 4, 2, fetch.OutcomeFailedRetryable, policy.NextWait, 4},
		{"a longer pause", 11, 0, 1, fetch.OutcomeFailedRetryable, policy.NextWait, 11},
	} {
		rig := newFetchRig(t, mcpFetchConfig{Allow: "example.org"})
		pauses := []int{tc.first, tc.second}
		rig.answer = func(req fetch.WorkerRequest) (fetchResult, error) {
			if len(req.RedirectHosts) != 1 {
				t.Errorf("%s: a request without the host list: %+v", tc.name, req)
			}
			pause := pauses[0]
			pauses = pauses[1:]
			if pause == 0 {
				return pageResult("# Berths\n"), nil
			}
			resp, err := comeBack(429, pause, 0)
			return fetchResult{WorkerResponse: resp}, err
		}
		ans := rig.f.fetch(context.Background(), mcpserver.FetchRequest{URL: "https://example.org/x", Harness: "agent"})
		if rig.fetches() != tc.asked || ans.Facts.Outcome != tc.outcome || ans.Facts.Next != tc.next || ans.Facts.RetryAfterS != tc.retryAfter {
			t.Errorf("%s: asked=%d facts=%+v", tc.name, rig.fetches(), ans.Facts)
		}
		if ans.Facts.FetchesToday != 1 {
			t.Errorf("%s: fetches_today=%d, want the call counted once", tc.name, ans.Facts.FetchesToday)
		}
		if tc.asked == 2 && !slices.Equal(rig.sleeps, []time.Duration{3 * time.Second}) {
			t.Errorf("%s: sleeps=%v", tc.name, rig.sleeps)
		}
	}
}
