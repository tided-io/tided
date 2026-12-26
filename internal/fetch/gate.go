package fetch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tided-io/tided/internal/netguard"
)

// RobotsVerdict is the robots.txt answer for one source URL, returned by a precheck request.
type RobotsVerdict struct {
	Origin       string `json:"origin"`
	Allowed      bool   `json:"allowed"`
	Outcome      string `json:"outcome"`
	Status       int    `json:"status,omitempty"`
	CrawlDelayMS int64  `json:"crawl_delay_ms,omitempty"`
	Policy       string `json:"policy,omitempty"`
}

// Precheck resolves the robots.txt verdict for req.Source. Every implementation runs the lookup
// inside a built-in fetch-worker child, so the keeper process itself opens no socket (R-17).
type Precheck func(ctx context.Context, req WorkerRequest) (WorkerResponse, error)

// PrecheckFunc, when set, replaces every built-in precheck runner. It exists so tests can answer
// prechecks in process; production code leaves it nil.
var PrecheckFunc Precheck

// precheckOr returns the test override when one is set, otherwise fallback.
func precheckOr(fallback Precheck) Precheck {
	if PrecheckFunc != nil {
		return PrecheckFunc
	}
	return fallback
}

// runBuiltinPrecheck answers one precheck in a single-shot built-in fetch-worker child.
func runBuiltinPrecheck(ctx context.Context, req WorkerRequest) (WorkerResponse, error) {
	bin := strings.TrimSpace(os.Getenv("TIDED_WORKER_BIN"))
	if bin == "" {
		self, err := os.Executable()
		if err != nil {
			return WorkerResponse{}, fmt.Errorf("resolve precheck worker binary: %w", err)
		}
		bin = self
	}
	return runWorkerProcess(ctx, bin, WorkerRequest{
		Source:         req.Source,
		Precheck:       true,
		HostIntervalMS: req.HostIntervalMS,
		MaxConcurrent:  req.MaxConcurrent,
	})
}

// executePrecheck answers a precheck request without fetching the source.
func executePrecheck(ctx context.Context, c *Client, req WorkerRequest) WorkerResponse {
	rr, err := c.RobotsInfo(ctx, req.Source)
	verdict := &RobotsVerdict{
		Origin:       rr.Origin,
		Allowed:      rr.Allowed,
		Outcome:      rr.Outcome,
		Status:       rr.StatusCode,
		CrawlDelayMS: rr.CrawlDelay.Milliseconds(),
		Policy:       rr.Policy,
	}
	if err != nil {
		return WorkerResponse{Robots: verdict, Error: err.Error()}
	}
	return WorkerResponse{Robots: verdict}
}

// pacerIdleAfter is how long an origin with nothing in flight stays in the pacer before it is
// dropped. It exceeds DefaultMaxCrawlDelay, so a dropped origin has no interval left to wait out.
const pacerIdleAfter = 10 * time.Minute

// pacerSweepEvery bounds how often acquire scans for idle origins.
const pacerSweepEvery = 1024

type originSlot struct {
	last  time.Time     // start time granted to the most recent dispatch
	inUse int           // dispatches in flight
	wake  chan struct{} // closed when a dispatch releases its slot
}

// originPacer spaces dispatches to one origin and bounds how many run at once. It lives in the
// keeper process, so it covers every external-driver dispatch the daemon makes to that origin.
type originPacer struct {
	mu      sync.Mutex
	origins map[string]*originSlot
	calls   int
	now     func() time.Time
	sleep   func(context.Context, time.Duration) error
}

var keeperPacer = &originPacer{}

func (p *originPacer) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *originPacer) pause(ctx context.Context, d time.Duration) error {
	if p.sleep != nil {
		return p.sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// sweepLocked drops origins that have nothing in flight and have been idle past pacerIdleAfter,
// so a long-lived daemon holds state only for origins it is actively dispatching to.
func (p *originPacer) sweepLocked(now time.Time) {
	for origin, st := range p.origins {
		if st.inUse == 0 && now.Sub(st.last) > pacerIdleAfter {
			delete(p.origins, origin)
		}
	}
}

// acquire waits for one of limit in-flight slots for origin, then until interval has passed since
// the previous dispatch to it. The returned func releases the slot.
func (p *originPacer) acquire(ctx context.Context, origin string, interval time.Duration, limit int) (func(), error) {
	if limit <= 0 {
		limit = DefaultMaxConcurrent
	}
	var st *originSlot
	for {
		p.mu.Lock()
		if p.origins == nil {
			p.origins = map[string]*originSlot{}
		}
		st = p.origins[origin]
		if st == nil {
			st = &originSlot{wake: make(chan struct{})}
			p.origins[origin] = st
		}
		if st.inUse < limit {
			st.inUse++
			break
		}
		wake := st.wake
		p.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	// p.mu is held here.
	now := p.clock()
	var wait time.Duration
	if next := st.last.Add(interval); !st.last.IsZero() && next.After(now) {
		wait = next.Sub(now)
		st.last = next
	} else {
		st.last = now
	}
	if p.calls++; p.calls%pacerSweepEvery == 0 {
		p.sweepLocked(now)
	}
	p.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			p.mu.Lock()
			st.inUse--
			close(st.wake)
			st.wake = make(chan struct{})
			p.mu.Unlock()
		})
	}
	if wait > 0 {
		if err := p.pause(ctx, wait); err != nil {
			release()
			return nil, err
		}
	}
	return release, nil
}

// CheckExternalSource answers whether an external driver may be started for rawURL: it validates
// the host, applies the operator opt-out and otherwise asks precheck for the robots.txt verdict.
// It returns the robots policy in force ("" when robots.txt was enforced, RobotsPolicyOptOut when
// the operator opted the host out), the origin's Crawl-delay, and the pacing origin ("" for a
// source that is not an http(s) URL, which has no robots.txt to consult and passes untouched).
// A nil precheck selects the single-shot built-in child.
func CheckExternalSource(ctx context.Context, rawURL string, precheck Precheck) (policy string, crawlDelay time.Duration, origin string, err error) {
	if precheck == nil {
		precheck = runBuiltinPrecheck
	}
	optOut, err := RobotsOptOutFromEnv()
	if err != nil {
		return "", 0, "", err
	}
	u, perr := parseWebURL(rawURL)
	if perr != nil {
		return "", 0, "", nil
	}
	if err := netguard.ValidateHost(u.Hostname(), netguard.DefaultPolicy()); err != nil {
		return "", 0, "", fmt.Errorf("%s: %w", u.String(), err)
	}
	origin = originOf(u)
	if optOut.Matches(u.Hostname()) {
		return RobotsPolicyOptOut, 0, origin, nil
	}
	resp, rerr := precheckOr(precheck)(ctx, WorkerRequest{Source: u.String(), Precheck: true})
	if rerr != nil {
		return "", 0, origin, fmt.Errorf("robots check: %w", rerr)
	}
	if resp.Robots == nil {
		return "", 0, origin, errors.New("robots check: precheck returned no verdict")
	}
	if !resp.Robots.Allowed {
		return "", 0, origin, fmt.Errorf("%s: disallowed by robots.txt", u.String())
	}
	return "", time.Duration(resp.Robots.CrawlDelayMS) * time.Millisecond, origin, nil
}

// GateExternalSource enforces robots.txt and per-origin pacing in the keeper before an external
// driver is started for rawURL (DR-011). It returns the slot release func and the robots policy
// in force.
func GateExternalSource(ctx context.Context, rawURL string, hostIntervalMS int64, maxConcurrent int) (release func(), policy string, err error) {
	release, policy, _, err = gateExternalSource(ctx, rawURL, hostIntervalMS, maxConcurrent, runBuiltinPrecheck)
	return release, policy, err
}

func gateExternalSource(ctx context.Context, rawURL string, hostIntervalMS int64, maxConcurrent int, precheck Precheck) (release func(), policy string, crawlDelay time.Duration, err error) {
	noop := func() {}
	policy, crawlDelay, origin, err := CheckExternalSource(ctx, rawURL, precheck)
	if err != nil {
		return noop, "", 0, err
	}
	if origin == "" {
		return noop, policy, crawlDelay, nil
	}
	interval := DefaultMinInterval
	if hostIntervalMS > 0 {
		interval = time.Duration(hostIntervalMS) * time.Millisecond
	}
	if crawlDelay > interval {
		interval = crawlDelay
	}
	rel, aerr := keeperPacer.acquire(ctx, origin, interval, maxConcurrent)
	if aerr != nil {
		return noop, "", 0, aerr
	}
	return rel, policy, crawlDelay, nil
}
