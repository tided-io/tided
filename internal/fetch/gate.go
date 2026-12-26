package fetch

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tided-io/tided/internal/netguard"
	"github.com/tided-io/tided/internal/weburl"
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

// precheckStub, when set, answers every precheck in place of a worker child. Only StubPrecheck
// sets it.
var (
	precheckStubMu sync.RWMutex
	precheckStub   Precheck
)

// TestingT is the part of *testing.T that StubPrecheck needs.
type TestingT interface {
	Helper()
	Cleanup(func())
}

// StubPrecheck answers every robots precheck with fn for the rest of one test and restores the
// worker child afterwards. It exists for tests that dispatch a fixture driver at a host that does
// not exist. Nothing outside a test calls it: the keeper's precheck is always a child of its own
// executable.
func StubPrecheck(t TestingT, fn Precheck) {
	t.Helper()
	precheckStubMu.Lock()
	prev := precheckStub
	precheckStub = perSourcePrecheck(fn)
	precheckStubMu.Unlock()
	t.Cleanup(func() {
		precheckStubMu.Lock()
		precheckStub = prev
		precheckStubMu.Unlock()
	})
}

// perSourcePrecheck lets a stub written for one source answer a request that carries several: it
// is asked once per source and the verdicts are returned together, as a worker child returns them.
func perSourcePrecheck(fn Precheck) Precheck {
	return func(ctx context.Context, req WorkerRequest) (WorkerResponse, error) {
		if len(req.PrecheckSources) == 0 {
			return fn(ctx, req)
		}
		var out WorkerResponse
		for i, src := range append([]string{req.Source}, req.PrecheckSources...) {
			one := req
			one.Source, one.PrecheckSources = src, nil
			resp, err := fn(ctx, one)
			if i == 0 {
				out = resp
			}
			if resp.Robots != nil {
				out.RobotsAll = append(out.RobotsAll, *resp.Robots)
			}
			if err != nil {
				return out, err
			}
		}
		return out, nil
	}
}

// precheckOr returns the test stub when one is set, otherwise fallback.
func precheckOr(fallback Precheck) Precheck {
	precheckStubMu.RLock()
	stub := precheckStub
	precheckStubMu.RUnlock()
	if stub != nil {
		return stub
	}
	return fallback
}

// runBuiltinPrecheck answers one precheck in a single-shot fetch-worker child of the keeper's own
// executable. No environment variable, driver slug or caller-supplied path chooses the binary: the
// robots.txt verdict is always the keeper's own code's.
func runBuiltinPrecheck(ctx context.Context, req WorkerRequest) (WorkerResponse, error) {
	bin, err := os.Executable()
	if err != nil {
		return WorkerResponse{}, fmt.Errorf("resolve precheck worker binary: %w", err)
	}
	return runWorkerProcess(ctx, bin, WorkerRequest{
		Source:          req.Source,
		PrecheckSources: req.PrecheckSources,
		Precheck:        true,
		HostIntervalMS:  req.HostIntervalMS,
		MaxConcurrent:   req.MaxConcurrent,
	})
}

// executePrecheck answers a precheck request without fetching any source. A request may carry
// several sources of one origin: robots.txt is read once and each source gets its own verdict, in
// the order Source, PrecheckSources. The first error ends the answer.
func executePrecheck(ctx context.Context, c *Client, req WorkerRequest) WorkerResponse {
	var resp WorkerResponse
	batch := len(req.PrecheckSources) > 0
	for i, src := range append([]string{req.Source}, req.PrecheckSources...) {
		rr, err := c.RobotsInfo(ctx, src)
		verdict := RobotsVerdict{
			Origin:       rr.Origin,
			Allowed:      rr.Allowed,
			Outcome:      rr.Outcome,
			Status:       rr.StatusCode,
			CrawlDelayMS: rr.CrawlDelay.Milliseconds(),
			Policy:       rr.Policy,
		}
		if i == 0 {
			first := verdict
			resp.Robots = &first
		}
		if batch {
			resp.RobotsAll = append(resp.RobotsAll, verdict)
		}
		if err != nil {
			// The failure travels as data, like any other worker failure, so the keeper reads a
			// robots.txt that could not be read as what it is and not as an unknown error.
			f := failResponse(err)
			resp.Error, resp.Outcome, resp.Reason, resp.Status, resp.RetryAfterS = f.Error, f.Outcome, f.Reason, f.Status, f.RetryAfterS
			return resp
		}
	}
	return resp
}

// pacerIdleAfter is the least time an origin with nothing in flight stays in the pacer before it
// is dropped. An origin that was asked for a longer interval is kept for that interval instead,
// so a dropped origin never has an interval left to wait out.
const pacerIdleAfter = 10 * time.Minute

// pacerSweepEvery is the least time between two scans for idle origins.
const pacerSweepEvery = time.Minute

type originSlot struct {
	last    time.Time     // the latest request to this origin the keeper made or booked
	longest time.Duration // the longest interval asked of this origin
	crawl   time.Duration // the Crawl-delay its robots.txt last asked for
	inUse   int           // dispatches in flight
	wake    chan struct{} // closed when a dispatch releases its slot
}

// originPacer keeps one clock per origin. Every request the keeper itself causes for an external
// driver advances it: the robots.txt precheck and the dispatch of the driver. Each of them waits
// its interval on that clock, so the first dispatch is spaced from the precheck that allowed it,
// and it bounds how many dispatches run at once. It lives in the keeper process, so it covers
// every external-driver dispatch the daemon makes to that origin. A built-in fetch paces inside
// its worker's own client and does not read this clock.
type originPacer struct {
	mu      sync.Mutex
	origins map[string]*originSlot
	swept   time.Time // when idle origins were last scanned for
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

// sweepLocked drops origins that have nothing in flight and have been idle longer than both
// pacerIdleAfter and the longest interval asked of them, so a long-lived daemon holds state only
// for origins it is dispatching to and never forgets an interval that is still running.
func (p *originPacer) sweepLocked(now time.Time) {
	for origin, st := range p.origins {
		idle := pacerIdleAfter
		if st.longest > idle {
			idle = st.longest
		}
		if st.inUse == 0 && now.Sub(st.last) > idle {
			delete(p.origins, origin)
		}
	}
	p.swept = now
}

// maybeSweepLocked scans for idle origins at most once per pacerSweepEvery, whatever the traffic.
func (p *originPacer) maybeSweepLocked(now time.Time) {
	if now.Sub(p.swept) >= pacerSweepEvery {
		p.sweepLocked(now)
	}
}

// slotLocked returns origin's state, creating it on first use. p.mu is held.
func (p *originPacer) slotLocked(origin string) *originSlot {
	if p.origins == nil {
		p.origins = map[string]*originSlot{}
	}
	st := p.origins[origin]
	if st == nil {
		st = &originSlot{wake: make(chan struct{})}
		p.origins[origin] = st
	}
	return st
}

// bookLocked books the next request to st's origin: no sooner than interval, or the origin's own
// Crawl-delay when that is longer, after the latest one. It returns how long the caller waits and
// a func that gives the booking back when the request is never made. p.mu is held.
func (p *originPacer) bookLocked(st *originSlot, interval time.Duration) (wait time.Duration, unbook func()) {
	now := p.clock()
	if st.crawl > interval {
		interval = st.crawl
	}
	if interval > st.longest {
		st.longest = interval
	}
	prev := st.last
	if next := st.last.Add(interval); !st.last.IsZero() && next.After(now) {
		wait = next.Sub(now)
		st.last = next
	} else {
		st.last = now
	}
	reserved := st.last
	p.maybeSweepLocked(now)
	return wait, func() {
		p.mu.Lock()
		// Given back unless a later request has already booked the turn after it.
		if st.last.Equal(reserved) {
			st.last = prev
		}
		p.mu.Unlock()
	}
}

// acquire waits for one of limit in-flight slots for origin, then until interval has passed since
// the latest request to it. The returned func releases the slot.
func (p *originPacer) acquire(ctx context.Context, origin string, interval time.Duration, limit int) (func(), error) {
	if limit <= 0 {
		limit = DefaultMaxConcurrent
	}
	var st *originSlot
	for {
		p.mu.Lock()
		st = p.slotLocked(origin)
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
	wait, unbook := p.bookLocked(st, interval)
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
			// The dispatch never started: its turn is given back.
			unbook()
			release()
			return nil, err
		}
	}
	return release, nil
}

// turn waits until interval has passed since the latest request to origin and books that moment,
// without taking an in-flight slot. The robots.txt precheck takes a turn: it is a request to the
// origin like any other.
func (p *originPacer) turn(ctx context.Context, origin string, interval time.Duration) error {
	p.mu.Lock()
	wait, unbook := p.bookLocked(p.slotLocked(origin), interval)
	p.mu.Unlock()
	if wait > 0 {
		if err := p.pause(ctx, wait); err != nil {
			unbook()
			return err
		}
	}
	return nil
}

// answered records that a robots.txt precheck for origin has just returned. The clock moves to
// now, so the dispatch that follows waits its interval from the precheck. When the precheck read
// a verdict, its Crawl-delay becomes the origin's, and later prechecks and dispatches honour it.
func (p *originPacer) answered(origin string, crawl time.Duration, verdict bool) {
	p.mu.Lock()
	st := p.slotLocked(origin)
	if now := p.clock(); now.After(st.last) {
		st.last = now
	}
	if verdict {
		st.crawl = crawl
		if crawl > st.longest {
			st.longest = crawl
		}
	}
	p.mu.Unlock()
}

// SourceCheck is the keeper's answer for one source it is about to hand to an external driver.
type SourceCheck struct {
	URL        string        // the normalised URL the keeper checked; the driver is given exactly this
	Origin     string        // scheme://host[:port], the pacing key
	Policy     string        // "" when robots.txt was enforced, RobotsPolicyOptOut under the operator opt-out
	CrawlDelay time.Duration // robots.txt Crawl-delay for the origin
}

// originPace lets a precheck take its turn on an origin's clock. It returns the func to call when
// the precheck has returned. A nil originPace checks without pacing and leaves no state behind.
type originPace func(origin string) (done func(crawl time.Duration, verdict bool), err error)

// CheckExternalSource answers whether an external driver may be started for rawURL: it parses the
// source, validates the host, applies the operator opt-out and otherwise asks precheck for the
// robots.txt verdict. A driver is started only for an http(s) URL the keeper could parse: a source
// it cannot parse has no robots.txt it can read and no host it can validate, so it is refused.
// The returned URL is the normalised form that was checked, and it is what the driver must be
// given, so the string a driver receives is never one the keeper read differently.
// A nil precheck selects the single-shot built-in child.
func CheckExternalSource(ctx context.Context, rawURL string, precheck Precheck) (SourceCheck, error) {
	checks, err := checkExternalSources(ctx, []string{rawURL}, precheck, nil)
	if err != nil {
		return SourceCheck{}, err
	}
	return checks[0], nil
}

// checkExternalSources checks every source before any driver is started. All of them are parsed
// and their hosts validated first, so one bad source refuses the run before a single request is
// made. Sources are then grouped by origin, and each origin is asked for its robots.txt once: one
// precheck carries all of that origin's sources. The checks come back in the order of rawURLs.
func checkExternalSources(ctx context.Context, rawURLs []string, precheck Precheck, pace originPace) ([]SourceCheck, error) {
	if precheck == nil {
		precheck = runBuiltinPrecheck
	}
	optOut, err := RobotsOptOutFromEnv()
	if err != nil {
		return nil, err
	}
	checks := make([]SourceCheck, len(rawURLs))
	byOrigin := map[string][]int{}
	var origins []string
	for i, raw := range rawURLs {
		u, perr := parseWebURL(raw)
		if perr != nil {
			return nil, failedConfig(ReasonInvalidRequest, fmt.Errorf("external driver source refused: %w", perr))
		}
		if !weburl.ASCIIHost(u.Hostname()) {
			// The driver opens this URL itself. A host in another script is mapped to ASCII by
			// each client's own table, so the host checked here would not be the host it reads.
			return nil, failedConfig(ReasonInvalidRequest, fmt.Errorf("external driver source refused: %s: write the host in its ASCII (punycode) form", u.String()))
		}
		if err := netguard.ValidateHost(u.Hostname(), netguard.DefaultPolicy()); err != nil {
			return nil, fmt.Errorf("%s: %w", u.String(), err)
		}
		checks[i] = SourceCheck{URL: u.String(), Origin: originOf(u)}
		if optOut.Matches(u.Hostname()) {
			// No robots.txt request is made for a host the operator opted out. That request was
			// also what resolved the name behind the dial guard, so the name is resolved here.
			if err := resolveOptedOutHost(ctx, u.Hostname()); err != nil {
				return nil, fmt.Errorf("%s: %w", u.String(), err)
			}
			checks[i].Policy = RobotsPolicyOptOut
			continue
		}
		if _, seen := byOrigin[checks[i].Origin]; !seen {
			origins = append(origins, checks[i].Origin)
		}
		byOrigin[checks[i].Origin] = append(byOrigin[checks[i].Origin], i)
	}
	for _, origin := range origins {
		idx := byOrigin[origin]
		sources := make([]string, len(idx))
		for k, i := range idx {
			sources[k] = checks[i].URL
		}
		answered := func(time.Duration, bool) {}
		if pace != nil {
			done, werr := pace(origin)
			if werr != nil {
				return nil, werr
			}
			answered = done
		}
		verdicts, verr := robotsVerdicts(ctx, precheck, sources)
		var crawl time.Duration
		for _, v := range verdicts {
			if d := time.Duration(v.CrawlDelayMS) * time.Millisecond; d > crawl {
				crawl = d
			}
		}
		// A precheck that failed read no Crawl-delay: the origin keeps the one it had.
		answered(crawl, verr == nil && len(verdicts) > 0)
		if verr != nil {
			return nil, verr
		}
		for k, i := range idx {
			v := verdicts[k]
			if !v.Allowed {
				return nil, failed(OutcomeFailedPermanent, ReasonRobotsDisallow, 0, fmt.Errorf("%s: disallowed by robots.txt", checks[i].URL))
			}
			if v.Policy == RobotsPolicyOptOut {
				// The worker allowed the source because the operator opted the host out there: carry the mark.
				checks[i].Policy = RobotsPolicyOptOut
			}
			checks[i].CrawlDelay = crawl
		}
	}
	return checks, nil
}

// lookupDispatchHost resolves a host and checks every address it resolves to against the network
// policy. Tests may substitute it.
var lookupDispatchHost = func(ctx context.Context, host string) error {
	_, err := netguard.ResolveAndValidate(ctx, host, netguard.DefaultPolicy())
	return err
}

// resolveOptedOutHost checks, for a host whose robots.txt precheck is skipped, what that precheck's
// dial guard would have checked: every address the name resolves to. A test that stubs the
// precheck dispatches at hosts that do not exist, so nothing is resolved for it.
func resolveOptedOutHost(ctx context.Context, host string) error {
	precheckStubMu.RLock()
	stubbed := precheckStub != nil
	precheckStubMu.RUnlock()
	if stubbed {
		return nil
	}
	return lookupDispatchHost(ctx, host)
}

// robotsVerdicts asks precheck for the robots.txt verdict on each of sources, which share one
// origin, in a single request. It returns the verdicts the precheck did read, and an error unless
// there is exactly one for every source.
func robotsVerdicts(ctx context.Context, precheck Precheck, sources []string) ([]RobotsVerdict, error) {
	resp, rerr := precheckOr(precheck)(ctx, WorkerRequest{Source: sources[0], PrecheckSources: sources[1:], Precheck: true})
	verdicts := resp.RobotsAll
	if len(sources) == 1 && len(verdicts) == 0 && resp.Robots != nil {
		verdicts = []RobotsVerdict{*resp.Robots}
	}
	if rerr != nil {
		// The worker's own robots.txt errors already say what they are.
		if strings.HasPrefix(rerr.Error(), "robots check: ") {
			return verdicts, rerr
		}
		return verdicts, fmt.Errorf("robots check: %w", rerr)
	}
	if len(verdicts) != len(sources) {
		return verdicts, fmt.Errorf("robots check: precheck returned %d verdicts for %d sources", len(verdicts), len(sources))
	}
	return verdicts, nil
}

// GateExternalSource enforces robots.txt and per-origin pacing in the keeper before an external
// driver is started for rawURL (DR-011). It returns the slot release func and the check, whose
// URL is the one to dispatch.
func GateExternalSource(ctx context.Context, rawURL string, hostIntervalMS int64, maxConcurrent int) (release func(), check SourceCheck, err error) {
	return gateExternalSource(ctx, rawURL, hostIntervalMS, maxConcurrent, runBuiltinPrecheck)
}

func gateExternalSource(ctx context.Context, rawURL string, hostIntervalMS int64, maxConcurrent int, precheck Precheck) (release func(), check SourceCheck, err error) {
	release, checks, err := gateExternalSources(ctx, []string{rawURL}, hostIntervalMS, maxConcurrent, precheck)
	if err != nil {
		return release, SourceCheck{}, err
	}
	return release, checks[0], nil
}

// GateExternalSources is GateExternalSource for a driver that is started once for several
// sources, as a discovery driver is for its seeds. Every source is checked, each origin's
// robots.txt is read once and that precheck takes its turn on the origin's clock, and one
// in-flight slot is held per distinct origin until release is called. The checks come back in
// the order of rawURLs.
func GateExternalSources(ctx context.Context, rawURLs []string, hostIntervalMS int64, maxConcurrent int) (release func(), checks []SourceCheck, err error) {
	return gateExternalSources(ctx, rawURLs, hostIntervalMS, maxConcurrent, runBuiltinPrecheck)
}

func gateExternalSources(ctx context.Context, rawURLs []string, hostIntervalMS int64, maxConcurrent int, precheck Precheck) (release func(), checks []SourceCheck, err error) {
	noop := func() {}
	base := DefaultMinInterval
	if hostIntervalMS > 0 {
		base = time.Duration(hostIntervalMS) * time.Millisecond
	}
	// A precheck is a request to the origin: it waits its turn on the origin's clock, and the
	// clock moves when it returns, so the dispatch below is spaced from it.
	pace := func(origin string) (func(time.Duration, bool), error) {
		if terr := keeperPacer.turn(ctx, origin, base); terr != nil {
			return nil, terr
		}
		return func(crawl time.Duration, verdict bool) { keeperPacer.answered(origin, crawl, verdict) }, nil
	}
	checks, err = checkExternalSources(ctx, rawURLs, precheck, pace)
	if err != nil {
		return noop, nil, err
	}
	intervals := map[string]time.Duration{}
	for _, check := range checks {
		interval := base
		if check.CrawlDelay > interval {
			interval = check.CrawlDelay
		}
		if interval > intervals[check.Origin] {
			intervals[check.Origin] = interval
		}
	}
	// One slot per origin, taken in a fixed order, so two runs that share origins never wait on
	// each other in a circle.
	origins := make([]string, 0, len(intervals))
	for origin := range intervals {
		origins = append(origins, origin)
	}
	sort.Strings(origins)
	held := make([]func(), 0, len(origins))
	releaseAll := func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i]()
		}
	}
	for _, origin := range origins {
		rel, aerr := keeperPacer.acquire(ctx, origin, intervals[origin], maxConcurrent)
		if aerr != nil {
			releaseAll()
			return noop, nil, aerr
		}
		held = append(held, rel)
	}
	return releaseAll, checks, nil
}
