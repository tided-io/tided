package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tided-io/tided/internal/budget"
	"github.com/tided-io/tided/internal/envelope"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/mcpserver"
	"github.com/tided-io/tided/internal/policy"
	"github.com/tided-io/tided/internal/store"
	"github.com/tided-io/tided/internal/weburl"
)

// The tided_fetch tool of `tided mcp -fetch` (DR-012, docs/design/agent-attach.md §3.3, §3.4).
// internal/mcpserver declares the tool and frames its answer; this file is what a call does. It
// lives in the command package so the server package stays free of anything that reaches the
// network.

const (
	maxFetchURLBytes     = 2048
	defaultFetchPerDay   = 200
	defaultFetchTTL      = 15 * time.Minute
	defaultFetchKeep     = 200
	maxFetchOriginWait   = 10 * time.Second
	fetchCallTimeout     = 150 * time.Second
	scratchSlugBytes     = 48
	scratchMinAge        = time.Minute // a page fetched this recently is never removed by retention
	refusedHostNotListed = "fetch_host_not_allowed"
	refusedPerDay        = "fetches_per_day"
	refusedOriginBusy    = "origin_busy"
	refusedCounter       = "fetch_count_unavailable"
)

// mcpFetchConfig is what the operator set on `tided mcp -fetch`.
type mcpFetchConfig struct {
	Allow    string        // -fetch-allow: a host list, "" for none
	AllowSet bool          // -fetch-allow was given on the command line, with whatever value
	PerDay   int           // -fetch-per-day
	TTL      time.Duration // -fetch-ttl
	Keep     int           // -fetch-keep
	Graph    string        // -fetch-graph
	Driver   string        // -fetch-driver: the one browser every page is read with, "" for the -auto flow
}

// mcpFetcher answers tided_fetch calls for one server process.
type mcpFetcher struct {
	cfg      mcpFetchConfig
	allow    fetch.HostList
	hasAllow bool
	entries  []string // the -fetch-allow entries as written, sent to the worker as redirect_hosts

	// Substituted by tests.
	now     func() time.Time
	sleep   func(context.Context, time.Duration) error
	auto    func(context.Context, fetch.WorkerRequest, string) (fetchResult, error)
	single  func(context.Context, fetch.WorkerRequest) (fetch.WorkerResponse, error)
	maxWait time.Duration // the longest a call waits for an origin's turn

	mu      sync.Mutex
	origins map[string]*originTurn
	storeMu sync.Mutex
}

// originTurn spaces and serialises this server's fetches to one origin.
type originTurn struct {
	slot  chan struct{} // holds one token while no fetch to the origin is in flight
	last  time.Time     // when the last fetch to the origin ended
	gap   time.Duration // the interval to keep after it: the default, or the origin's Crawl-delay
	users int           // calls holding or waiting for the turn; the sweep leaves such an origin
}

// newMCPFetcher validates the operator's settings. An invalid host list is an error, so a server
// asked to contain the tool never starts uncontained.
func newMCPFetcher(cfg mcpFetchConfig) (*mcpFetcher, error) {
	f := &mcpFetcher{
		cfg:   cfg,
		now:   time.Now,
		sleep: autoSleep,
		auto:  runFetchAuto,
		single: func(ctx context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
			return runFetchWorker(ctx, req)
		},
		maxWait: maxFetchOriginWait,
		origins: map[string]*originTurn{},
	}
	if cfg.AllowSet && strings.TrimSpace(cfg.Allow) == "" {
		return nil, errors.New("-fetch-allow: the host list is empty; name the hosts, or leave the flag out to run without a list")
	}
	if strings.TrimSpace(cfg.Allow) != "" {
		list, err := fetch.ParseHostList(cfg.Allow)
		if err != nil {
			return nil, fmt.Errorf("-fetch-allow: %w", err)
		}
		f.allow, f.hasAllow = list, true
		for _, part := range strings.Split(cfg.Allow, ",") {
			f.entries = append(f.entries, strings.TrimSpace(part))
		}
		if cfg.Graph != "" {
			return nil, fmt.Errorf("-fetch-graph applies without -fetch-allow: a host list limits the tool to the HTTP fetch, which takes no escalation step")
		}
	}
	if cfg.Driver != "" {
		if err := checkFetchDriver(cfg.Driver); err != nil {
			return nil, fmt.Errorf("-fetch-driver: %w", err)
		}
		if f.hasAllow {
			return nil, errors.New("-fetch-driver applies without -fetch-allow: a browser cannot be held to a host list")
		}
		if cfg.Graph != "" {
			return nil, errors.New("-fetch-graph applies without -fetch-driver: with one browser for every page there is no step to choose")
		}
	}
	if cfg.Graph != "" {
		// A graph that cannot decide is found when the server starts, not on a model's first call.
		if err := policy.CheckFetchGraph(context.Background(), cfg.Graph); err != nil {
			return nil, fmt.Errorf("-fetch-graph: %w", err)
		}
	}
	if cfg.PerDay < 1 {
		return nil, fmt.Errorf("-fetch-per-day: want a count of 1 or more, got %d", cfg.PerDay)
	}
	if cfg.TTL < 0 {
		return nil, fmt.Errorf("-fetch-ttl: want a duration of 0 or more, got %s", cfg.TTL)
	}
	if cfg.Keep < 1 {
		return nil, fmt.Errorf("-fetch-keep: want a count of 1 or more, got %d", cfg.Keep)
	}
	return f, nil
}

// note is the operator sentence the server adds to the tool description and its instructions.
func (f *mcpFetcher) note() string {
	switch {
	case f.hasAllow:
		return "This server fetches over HTTP from these hosts only: " + strings.Join(f.entries, ", ") + "."
	case f.cfg.Driver != "":
		return "This server opens every page in a browser (" + f.cfg.Driver + ")."
	}
	return ""
}

// checkFetchDriver reports whether name is a browser every page can be read with. Whether that
// browser can run is left to the fetch, which says so as a typed result: a server that did not
// start for it would take the read tools with it.
func checkFetchDriver(name string) error {
	if strings.EqualFold(strings.TrimSpace(name), "http") {
		return errors.New("http is no browser; without the flag every page is fetched over HTTP first")
	}
	return fetch.ValidateDriver(name)
}

// scratchName is the module a URL is stored under: a readable slug and 16 hex digits of the
// SHA-256 of the normalised URL.
func scratchName(norm string) string {
	s := strings.TrimPrefix(strings.TrimPrefix(norm, "https://"), "http://")
	var b strings.Builder
	dash := true // no leading dash
	for i := 0; i < len(s) && b.Len() < scratchSlugBytes; i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			b.WriteByte(c)
			dash = false
		case !dash:
			b.WriteByte('-')
			dash = true
		}
	}
	slug := strings.TrimRight(b.String(), "-")
	if slug == "" {
		slug = "page"
	}
	sum := sha256.Sum256([]byte(norm))
	return slug + "-" + hex.EncodeToString(sum[:8])
}

// fetch performs one tided_fetch call.
func (f *mcpFetcher) fetch(ctx context.Context, req mcpserver.FetchRequest) mcpserver.FetchAnswer {
	ctx, cancel := context.WithTimeout(ctx, fetchCallTimeout)
	defer cancel()
	now := f.now().UTC()
	facts := mcpserver.FetchFacts{FetchesPerDay: f.cfg.PerDay, FetchesToday: budget.Fetches(req.Harness, now)}
	answer := func() mcpserver.FetchAnswer { return mcpserver.FetchAnswer{Facts: facts} }

	// 1. One web address under R-63. A string that is not one is not echoed.
	var u *url.URL
	if len(req.URL) <= maxFetchURLBytes {
		u, _ = weburl.Parse(strings.TrimSpace(req.URL))
	}
	if u == nil {
		facts.Outcome, facts.Reason, facts.Next = fetch.OutcomeFailedConfig, fetch.ReasonInvalidRequest, policy.NextFixConfig
		return answer()
	}
	u.Fragment, u.RawFragment = "", ""
	norm := u.String()
	facts.RequestedURL = norm

	// 2. The operator's host list, before anything is requested.
	if f.hasAllow && !f.allow.Matches(u.Hostname()) {
		facts.Refused, facts.Next = refusedHostNotListed, policy.NextStop
		return answer()
	}

	// 3. The read budget of the project the server serves. When the day's tokens are spent no
	// text can be returned, so nothing is fetched and nothing is counted.
	ceilings := envelope.Ceilings(req.Project)
	if d := budget.Decide(ceilings, req.Harness, now, 0, envelope.Estimate); d.Refused != "" {
		facts.Refused, facts.Next = d.Refused, policy.NextStop
		return answer()
	}

	// 4. A stored copy answers a continued read, and a first read while it is within the TTL.
	name := scratchName(norm)
	stored, haveStored := f.storedCopy(name, norm)
	if haveStored && (req.Resume || now.Sub(stored.LastSuccess) < f.cfg.TTL) {
		facts.Outcome, facts.Next, facts.Cached = fetch.OutcomeFetched, policy.NextDone, true
		return mcpserver.FetchAnswer{Facts: facts, Project: store.ScratchProject, Module: name}
	}

	// 5. One fetch from the harness's count for the day.
	used, ok, err := budget.TakeFetch(req.Harness, now, f.cfg.PerDay)
	facts.FetchesToday = used
	if err != nil {
		facts.Refused, facts.Next = refusedCounter, policy.NextStop
		return answer()
	}
	if !ok {
		facts.Refused, facts.Next = refusedPerDay, policy.NextStop
		return answer()
	}

	// 6. The origin's turn: one fetch to an origin at a time, spaced by its interval.
	done, wait, err := f.takeTurn(ctx, u.Scheme+"://"+u.Host)
	if err != nil {
		if gerr := budget.GiveBackFetch(req.Harness, now); gerr == nil {
			facts.FetchesToday--
		}
		facts.Refused, facts.Next = refusedOriginBusy, policy.NextWait
		facts.RetryAfterS = int(math.Ceil(wait.Seconds()))
		if facts.RetryAfterS < 1 {
			facts.RetryAfterS = 1
		}
		return answer()
	}

	// 7. The fetch: with a host list, the built-in HTTP fetch held to the list; with a driver, that
	// browser; without either, the -auto flow (the HTTP fetch and at most one browser fetch and one
	// probe). Each asks once more when the source asked for a short pause, as far as the driver
	// reports one.
	base := fetch.WorkerRequest{Source: norm, Shape: "page", MaxBytes: ceilings.BytesPerFetch}
	if haveStored && f.cfg.Driver == "" {
		// A browser asks for the whole page each time.
		base.ETag, base.LastModified = stored.ETag, stored.LastModified
	}
	var res fetchResult
	var ferr error
	if f.hasAllow || f.cfg.Driver != "" {
		base.RedirectHosts = f.entries
		base.Driver, base.Render = f.cfg.Driver, f.cfg.Driver == "chrome"
		resp, werr := f.single(ctx, base)
		if pause, short := shortPause(typedResponse(resp, werr)); short && f.sleep(ctx, pause) == nil {
			if again, err := f.single(ctx, base); ctx.Err() == nil {
				resp, werr = again, err
			}
		}
		res, ferr = resultForSingleFetch(base, resp, werr), werr
	} else {
		res, ferr = f.auto(ctx, base, f.cfg.Graph)
	}
	crawl := time.Duration(res.CrawlDelayMS) * time.Millisecond
	done(crawl)
	if res.Outcome == "" {
		// The run ended without a typed result: the operator's graph failed, or the call was
		// cancelled before the first fetch.
		class, reason, status, retryAfter := fetch.ClassifyError(ferr)
		res.Outcome, res.Reason, res.Status, res.RetryAfterS = class, reason, status, retryAfter
		if res.Outcome == "" {
			res.Outcome, res.Reason = fetch.OutcomeFailedRetryable, fetch.ReasonUnclassified
		}
		res.Next = policy.NextStop
	}
	facts.Outcome, facts.Status, facts.Reason, facts.RetryAfterS = res.Outcome, res.Status, res.Reason, res.RetryAfterS
	facts.Next, facts.NextCommand, facts.Driver = res.Next, res.NextCommand, res.Driver
	for _, h := range res.Hops {
		if h.Step == "fetch" || h.Step == "decide" || h.Step == "probe" {
			facts.Hops = append(facts.Hops, mcpserver.FetchHop{Step: h.Step, Driver: h.Driver, Outcome: h.Outcome, Reason: h.Reason, Status: h.Status, Action: h.Action})
		}
	}
	var locations []string
	final := strings.TrimSpace(res.FinalURL)
	if final != "" && final != norm {
		facts.Redirected = true
		locations = append(locations, "final_url "+final)
	}
	for _, c := range res.Candidates {
		locations = append(locations, c.Kind+" "+c.URL)
	}

	// 8. A fetched page is stored; a 304 confirms the stored copy; nothing else is stored.
	ans := mcpserver.FetchAnswer{Locations: locations}
	switch {
	case res.Outcome == fetch.OutcomeFetched && f.hasAllow && final != "" && !f.finalHostListed(final):
		// The worker holds every hop to the list; a final URL outside it means that did not hold.
		facts.Outcome, facts.Reason, facts.Next = fetch.OutcomeFailedPermanent, fetch.ReasonRedirectRefused, policy.NextStop
		ans.Locations = nil
	case res.Outcome == fetch.OutcomeFetched:
		if err := f.storePage(name, norm, res.WorkerResponse); err != nil {
			facts.Stored = "failed"
			break
		}
		ans.Project, ans.Module = store.ScratchProject, name
	case res.Outcome == fetch.OutcomeUnchanged && haveStored:
		if err := store.TouchNotModifiedWithPolicy(store.ScratchProject, name, res.ETag, res.LastModified, res.RobotsPolicy); err != nil {
			facts.Stored = "failed"
			break
		}
		facts.Next = policy.NextDone
		ans.Project, ans.Module = store.ScratchProject, name
	}
	ans.Facts = facts
	return ans
}

// storedCopy returns the state of the stored page for a URL, when there is one with content.
func (f *mcpFetcher) storedCopy(name, norm string) (store.State, bool) {
	m, err := store.Get(store.ScratchProject, name)
	if err != nil || m.Source != norm {
		return store.State{}, false
	}
	st := store.GetState(store.ScratchProject, name)
	if st.Versions == 0 || st.LastSuccess.IsZero() {
		return store.State{}, false
	}
	return st, true
}

func (f *mcpFetcher) finalHostListed(final string) bool {
	fu, err := weburl.Parse(final)
	return err == nil && f.allow.Matches(fu.Hostname())
}

// storePage writes a fetched page into the scratch project and applies retention.
func (f *mcpFetcher) storePage(name, norm string, resp fetch.WorkerResponse) error {
	f.storeMu.Lock()
	defer f.storeMu.Unlock()
	ttl := f.cfg.TTL
	if ttl <= 0 {
		ttl = time.Second
	}
	m := store.Module{Project: store.ScratchProject, Name: name, Source: norm, Schedule: ttl.String(), Shape: "page", KeepVersions: 1}
	if err := store.Add(m); err != nil {
		// The name is held by another source: a 64-bit collision, or a manifest written by hand.
		if rerr := store.Remove(store.ScratchProject, name); rerr != nil {
			return err
		}
		if err = store.Add(m); err != nil {
			return err
		}
	}
	var srcAsOf time.Time
	if resp.SourceAsOf != "" {
		if parsed, perr := time.Parse(time.RFC3339, resp.SourceAsOf); perr == nil {
			srcAsOf = parsed.UTC()
		}
	}
	if _, err := store.PutFilesWithMeta(store.ScratchProject, name, titled(resp.ToStoreFiles(), resp.Title), store.PutMeta{
		ETag:            resp.ETag,
		LastModified:    resp.LastModified,
		SourceAsOf:      srcAsOf,
		SourceAsOfBasis: resp.SourceAsOfBasis,
		RobotsPolicy:    resp.RobotsPolicy,
	}); err != nil {
		return err
	}
	f.prune(name)
	return nil
}

// titled puts the title of a page above its text. An agent then has both from the one fetch, from
// a stored copy too, inside the fence that holds everything a page wrote.
func titled(files []store.File, title string) []store.File {
	if title == "" {
		return files
	}
	for i, f := range files {
		if f.Path == store.Path {
			files[i].Content = append([]byte("title: "+title+"\n\n"), f.Content...)
		}
	}
	return files
}

// prune removes the least recently fetched pages beyond -fetch-keep. The page just stored and
// pages fetched within the last minute stay, so a page another call is reading is not taken away.
func (f *mcpFetcher) prune(keepName string) {
	mods, _ := store.List(store.ScratchProject)
	if len(mods) <= f.cfg.Keep {
		return
	}
	type aged struct {
		name string
		last time.Time
	}
	var pages []aged
	for _, m := range mods {
		st := store.GetState(m.Project, m.Name)
		last := st.LastSuccess
		if last.IsZero() {
			last = st.LastAttempt
		}
		pages = append(pages, aged{m.Name, last})
	}
	sort.Slice(pages, func(i, j int) bool { return pages[i].last.Before(pages[j].last) })
	now := f.now()
	for _, p := range pages[:len(pages)-f.cfg.Keep] {
		if p.name == keepName || now.Sub(p.last) < scratchMinAge {
			continue
		}
		_ = store.Remove(store.ScratchProject, p.name)
	}
}

// takeTurn waits for this server's turn at an origin: no other fetch to it in flight, and the
// origin's interval passed since the last one ended. The wait is bounded; past the bound it
// returns an error and how long the caller should stay away. done records the end of the fetch
// and the Crawl-delay the origin's robots.txt gave.
func (f *mcpFetcher) takeTurn(ctx context.Context, origin string) (done func(crawl time.Duration), wait time.Duration, err error) {
	f.mu.Lock()
	t := f.origins[origin]
	if t == nil {
		t = &originTurn{slot: make(chan struct{}, 1), gap: fetch.DefaultMinInterval}
		t.slot <- struct{}{}
		f.origins[origin] = t
	}
	t.users++
	gap := t.gap
	f.mu.Unlock()
	leave := func() {
		f.mu.Lock()
		t.users--
		f.mu.Unlock()
	}

	bound := time.NewTimer(f.maxWait)
	defer bound.Stop()
	start := f.now()
	select {
	case <-t.slot:
	case <-bound.C:
		leave()
		return nil, gap, fmt.Errorf("origin %s: another fetch is in flight", origin)
	case <-ctx.Done():
		leave()
		return nil, gap, ctx.Err()
	}
	f.mu.Lock()
	wait = t.gap - f.now().Sub(t.last)
	f.mu.Unlock()
	if wait > 0 {
		if wait > f.maxWait-f.now().Sub(start) {
			t.slot <- struct{}{}
			leave()
			return nil, wait, fmt.Errorf("origin %s: its interval has %s to run", origin, wait.Round(time.Millisecond))
		}
		if serr := f.sleep(ctx, wait); serr != nil {
			t.slot <- struct{}{}
			leave()
			return nil, wait, serr
		}
	}
	return func(crawl time.Duration) {
		f.mu.Lock()
		t.last = f.now()
		t.gap = fetch.DefaultMinInterval
		if crawl > t.gap {
			t.gap = crawl
		}
		t.users--
		f.sweepOriginsLocked()
		f.mu.Unlock()
		t.slot <- struct{}{}
	}, 0, nil
}

// sweepOriginsLocked forgets origins that have been idle for longer than any interval, once the
// map has grown, so a long-running server does not keep one entry per origin it ever fetched.
func (f *mcpFetcher) sweepOriginsLocked() {
	if len(f.origins) <= 256 {
		return
	}
	now := f.now()
	for o, t := range f.origins {
		if t.users > 0 {
			continue
		}
		if idle := now.Sub(t.last); idle > 10*time.Minute && idle > t.gap {
			delete(f.origins, o)
		}
	}
}
