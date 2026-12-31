package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tided-io/tided/internal/budget"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/mcpserver"
	"github.com/tided-io/tided/internal/policy"
	"github.com/tided-io/tided/internal/store"
)

// fetchRig is a tided_fetch handler whose worker, clock and sleep are the test's.
type fetchRig struct {
	f      *mcpFetcher
	mu     sync.Mutex
	offset time.Duration         // added to the real clock, which the store stamps with
	sleeps []time.Duration       // every wait the handler asked for
	autos  []fetch.WorkerRequest // requests that reached the -auto flow
	single []fetch.WorkerRequest // requests that reached the single HTTP fetch
	answer func(fetch.WorkerRequest) (fetchResult, error)
}

func pageResult(body string) fetchResult {
	return fetchResult{
		WorkerResponse: fetch.WorkerResponse{
			Outcome: fetch.OutcomeFetched,
			Status:  200,
			Files:   []fetch.WorkerFile{{Path: store.Path, Content: []byte(body), MIMEType: "text/markdown"}},
		},
		Driver: "http",
		Next:   policy.NextDone,
		Hops:   []fetchHop{{Step: "fetch", Driver: "http", Outcome: fetch.OutcomeFetched, Status: 200}},
	}
}

func newFetchRig(t *testing.T, cfg mcpFetchConfig) *fetchRig {
	t.Helper()
	t.Setenv("TIDED_HOME", t.TempDir())
	if cfg.PerDay == 0 {
		cfg.PerDay = defaultFetchPerDay
	}
	if cfg.TTL == 0 {
		cfg.TTL = defaultFetchTTL
	}
	if cfg.Keep == 0 {
		cfg.Keep = defaultFetchKeep
	}
	f, err := newMCPFetcher(cfg)
	if err != nil {
		t.Fatalf("newMCPFetcher: %v", err)
	}
	r := &fetchRig{f: f, answer: func(req fetch.WorkerRequest) (fetchResult, error) { return pageResult("# " + req.Source + "\n"), nil }}
	f.now = func() time.Time {
		r.mu.Lock()
		defer r.mu.Unlock()
		return time.Now().Add(r.offset)
	}
	f.sleep = func(_ context.Context, d time.Duration) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.sleeps = append(r.sleeps, d)
		r.offset += d
		return nil
	}
	f.auto = func(_ context.Context, req fetch.WorkerRequest, _ string) (fetchResult, error) {
		r.mu.Lock()
		r.autos = append(r.autos, req)
		answer := r.answer
		r.mu.Unlock()
		return answer(req)
	}
	f.single = func(_ context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		r.mu.Lock()
		r.single = append(r.single, req)
		answer := r.answer
		r.mu.Unlock()
		res, err := answer(req)
		return res.WorkerResponse, err
	}
	return r
}

func (r *fetchRig) advance(d time.Duration) {
	r.mu.Lock()
	r.offset += d
	r.mu.Unlock()
}

func (r *fetchRig) call(url string) mcpserver.FetchAnswer {
	return r.f.fetch(context.Background(), mcpserver.FetchRequest{URL: url, Harness: "agent"})
}

func (r *fetchRig) fetches() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.autos) + len(r.single)
}

func scratchPages(t *testing.T) []string {
	t.Helper()
	mods, _ := store.List(store.ScratchProject)
	var out []string
	for _, m := range mods {
		out = append(out, m.Source)
	}
	return out
}

func TestMCPFetchStoresAPageAndAnswersRepeatsFromTheStore(t *testing.T) {
	r := newFetchRig(t, mcpFetchConfig{TTL: 15 * time.Minute})
	r.answer = func(req fetch.WorkerRequest) (fetchResult, error) {
		res := pageResult("# Guide\n")
		res.ETag, res.RobotsPolicy = `"v1"`, fetch.RobotsPolicyOptOut
		return res, nil
	}

	// The URL is fetched in its normalised spelling and without its fragment.
	first := r.call("HTTPS://Example.org/docs/../guide#install")
	if first.Facts.Outcome != fetch.OutcomeFetched || first.Facts.Next != policy.NextDone || first.Facts.Cached || first.Facts.FetchesToday != 1 {
		t.Fatalf("first call: %+v", first.Facts)
	}
	if first.Facts.RequestedURL != "https://example.org/guide" || first.Project != store.ScratchProject || first.Module == "" {
		t.Fatalf("first call: requested=%q project=%q module=%q", first.Facts.RequestedURL, first.Project, first.Module)
	}
	if got := r.autos[0]; got.Source != "https://example.org/guide" || got.Shape != "page" || got.Driver != "" || got.Render || len(got.Headers) != 0 || got.ETag != "" {
		t.Fatalf("the worker request carries more than a URL: %+v", got)
	}
	m, err := store.Get(store.ScratchProject, first.Module)
	if err != nil || m.Source != "https://example.org/guide" || m.Shape != "page" || m.KeepVersions != 1 || m.Schedule != "15m0s" {
		t.Fatalf("stored module: %+v, %v", m, err)
	}
	if st := store.GetState(store.ScratchProject, first.Module); st.RobotsPolicy != fetch.RobotsPolicyOptOut || st.ETag != `"v1"` {
		t.Fatalf("stored state lost the robots policy or the validator: %+v", st)
	}

	// Inside the TTL a repeat, under any spelling of the same address, costs no fetch.
	for _, again := range []string{"https://example.org/guide", "https://example.org/guide#other", "https://EXAMPLE.org/./guide"} {
		got := r.call(again)
		if !got.Facts.Cached || got.Module != first.Module || got.Facts.FetchesToday != 1 || got.Facts.Next != policy.NextDone {
			t.Fatalf("repeat %q: %+v module=%q", again, got.Facts, got.Module)
		}
	}
	if r.fetches() != 1 {
		t.Fatalf("%d fetches after repeats inside the TTL, want 1", r.fetches())
	}

	// Past the TTL the page is revalidated with the stored validator; a 304 confirms the copy.
	r.advance(16 * time.Minute)
	r.answer = func(req fetch.WorkerRequest) (fetchResult, error) {
		return fetchResult{WorkerResponse: fetch.WorkerResponse{Outcome: fetch.OutcomeUnchanged, NotModified: true, Status: 304, ETag: `"v1"`}, Driver: "http", Next: policy.NextDone}, nil
	}
	third := r.call("https://example.org/guide")
	if r.fetches() != 2 || r.autos[1].ETag != `"v1"` {
		t.Fatalf("past the TTL: %d fetches, validator %q", r.fetches(), r.autos[len(r.autos)-1].ETag)
	}
	if third.Facts.Outcome != fetch.OutcomeUnchanged || third.Facts.Next != policy.NextDone || third.Module != first.Module || third.Facts.Cached || third.Facts.FetchesToday != 2 {
		t.Fatalf("revalidated: %+v module=%q", third.Facts, third.Module)
	}
	if st := store.GetState(store.ScratchProject, first.Module); st.RobotsPolicy != "" {
		t.Fatalf("a confirming fetch that checked robots.txt left the opt-out mark: %q", st.RobotsPolicy)
	}

	// A continued read is answered from the stored copy however old it is.
	r.advance(48 * time.Hour)
	cont := r.f.fetch(context.Background(), mcpserver.FetchRequest{URL: "https://example.org/guide", Harness: "agent", Resume: true})
	if !cont.Facts.Cached || cont.Module != first.Module || r.fetches() != 2 {
		t.Fatalf("continued read: %+v, %d fetches", cont.Facts, r.fetches())
	}
}

func TestMCPFetchRefusesWhatIsNotOneWebAddress(t *testing.T) {
	r := newFetchRig(t, mcpFetchConfig{})
	for _, bad := range []string{
		"", "   ", "example.org/page", "/etc/passwd", "ftp://example.org/x", "file:///etc/passwd", "javascript:alert(1)",
		"http://user:secret@example.org/", "http:///nohost", "https://example.org/%zz",
		"https://example.org/" + strings.Repeat("a", maxFetchURLBytes),
	} {
		got := r.call(bad)
		if got.Facts.Outcome != fetch.OutcomeFailedConfig || got.Facts.Reason != fetch.ReasonInvalidRequest || got.Facts.Next != policy.NextFixConfig {
			t.Errorf("%.40q: %+v, want failed_config invalid_request fix_config", bad, got.Facts)
		}
		if got.Facts.RequestedURL != "" || got.Module != "" || len(got.Locations) != 0 {
			t.Errorf("%.40q: the refused string was echoed or stored: %+v", bad, got)
		}
	}
	if r.fetches() != 0 || budget.Fetches("agent", time.Now().UTC()) != 0 {
		t.Fatalf("refused strings cost %d fetches and %d counts", r.fetches(), budget.Fetches("agent", time.Now().UTC()))
	}
}

func TestMCPFetchStopsAtTheDailyCeiling(t *testing.T) {
	r := newFetchRig(t, mcpFetchConfig{PerDay: 2})
	for _, u := range []string{"https://a.example/1", "https://b.example/2"} {
		if got := r.call(u); got.Facts.Outcome != fetch.OutcomeFetched {
			t.Fatalf("%s: %+v", u, got.Facts)
		}
	}
	over := r.call("https://c.example/3")
	if over.Facts.Refused != refusedPerDay || over.Facts.Next != policy.NextStop || over.Facts.Outcome != "" || over.Facts.FetchesToday != 2 || over.Facts.FetchesPerDay != 2 {
		t.Fatalf("at the ceiling: %+v", over.Facts)
	}
	if r.fetches() != 2 {
		t.Fatalf("%d fetches, want 2", r.fetches())
	}
	// What is already stored is still served, and another harness has its own count.
	if got := r.call("https://a.example/1"); !got.Facts.Cached || got.Module == "" {
		t.Fatalf("a stored page at the ceiling: %+v", got.Facts)
	}
	other := r.f.fetch(context.Background(), mcpserver.FetchRequest{URL: "https://c.example/3", Harness: "other-agent"})
	if other.Facts.Outcome != fetch.OutcomeFetched || other.Facts.FetchesToday != 1 {
		t.Fatalf("another harness: %+v", other.Facts)
	}
}

func TestMCPFetchHostListContainsTheTool(t *testing.T) {
	r := newFetchRig(t, mcpFetchConfig{Allow: "docs.example.org, *.example.net"})
	if note := r.f.note(); !strings.Contains(note, "docs.example.org, *.example.net") || !strings.Contains(note, "over HTTP") {
		t.Fatalf("note = %q", note)
	}

	// A host off the list: nothing requested, nothing counted.
	off := r.call("https://evil.example/collect?d=secret")
	if off.Facts.Refused != refusedHostNotListed || off.Facts.Next != policy.NextStop || r.fetches() != 0 || off.Facts.FetchesToday != 0 {
		t.Fatalf("unlisted host: %+v, %d fetches", off.Facts, r.fetches())
	}

	// A listed host: the single HTTP fetch, carrying the list for every hop; never the -auto flow.
	on := r.call("https://docs.example.org/guide")
	if on.Facts.Outcome != fetch.OutcomeFetched || on.Module == "" || len(r.autos) != 0 || len(r.single) != 1 {
		t.Fatalf("listed host: %+v autos=%d single=%d", on.Facts, len(r.autos), len(r.single))
	}
	if got := strings.Join(r.single[0].RedirectHosts, "|"); got != "docs.example.org|*.example.net" {
		t.Fatalf("redirect_hosts = %q", got)
	}
	if req := r.single[0]; req.Driver != "" || req.Render {
		t.Fatalf("the contained fetch names a browser: %+v", req)
	}

	// If a final URL off the list ever came back, its content is neither stored nor located.
	r.answer = func(req fetch.WorkerRequest) (fetchResult, error) {
		res := pageResult("# elsewhere\n")
		res.FinalURL = "https://evil.example/landed"
		return res, nil
	}
	leaked := r.call("https://docs.example.org/redirects")
	if leaked.Facts.Outcome != fetch.OutcomeFailedPermanent || leaked.Facts.Reason != fetch.ReasonRedirectRefused || leaked.Module != "" || len(leaked.Locations) != 0 {
		t.Fatalf("final URL off the list: %+v module=%q locations=%v", leaked.Facts, leaked.Module, leaked.Locations)
	}
	if got := scratchPages(t); len(got) != 1 || got[0] != "https://docs.example.org/guide" {
		t.Fatalf("scratch pages: %v", got)
	}

	for _, bad := range []mcpFetchConfig{
		{Allow: "https://docs.example.org", PerDay: 1, Keep: 1},
		{Allow: "docs.example.org,", PerDay: 1, Keep: 1},
		{Allow: "docs.example.org", Graph: "graph.json", PerDay: 1, Keep: 1},
		{Graph: filepath.Join(t.TempDir(), "absent.graphula.json"), PerDay: 1, Keep: 1},
		{PerDay: 0, Keep: 1},
		{PerDay: 1, Keep: 0},
		{PerDay: 1, Keep: 1, TTL: -time.Second},
	} {
		if _, err := newMCPFetcher(bad); err == nil {
			t.Errorf("newMCPFetcher accepted %+v", bad)
		}
	}
}

func TestMCPFetchSpacesCallsToOneOrigin(t *testing.T) {
	r := newFetchRig(t, mcpFetchConfig{})
	crawl := int64(0)
	r.answer = func(req fetch.WorkerRequest) (fetchResult, error) {
		res := pageResult("# " + req.Source + "\n")
		res.CrawlDelayMS = crawl
		return res, nil
	}
	sleeps := func() []time.Duration {
		r.mu.Lock()
		defer r.mu.Unlock()
		return append([]time.Duration(nil), r.sleeps...)
	}

	r.call("https://site.example/a")
	if got := sleeps(); len(got) != 0 {
		t.Fatalf("the first call to an origin waited: %v", got)
	}
	// The next call follows at once: it waits out the default interval.
	crawl = 3000
	r.call("https://site.example/b")
	if got := sleeps(); len(got) != 1 || got[0] <= 0 || got[0] > fetch.DefaultMinInterval {
		t.Fatalf("second call: sleeps %v, want one of at most %s", got, fetch.DefaultMinInterval)
	}
	// That fetch reported Crawl-delay 3s, which the following call keeps.
	crawl = 30000
	r.call("https://site.example/c")
	if got := sleeps(); len(got) != 2 || got[1] < 2900*time.Millisecond || got[1] > 3*time.Second {
		t.Fatalf("third call: sleeps %v, want about 3s", got)
	}
	// Another origin has its own clock.
	r.call("https://other.example/a")
	if got := sleeps(); len(got) != 2 {
		t.Fatalf("a call to another origin waited: %v", got)
	}
	// Crawl-delay 30s is longer than a call waits: the tool says when to come back, the count is
	// returned, and nothing is requested.
	before := r.fetches()
	busy := r.call("https://site.example/d")
	if busy.Facts.Refused != refusedOriginBusy || busy.Facts.Next != policy.NextWait || busy.Facts.RetryAfterS < 29 || busy.Facts.RetryAfterS > 30 {
		t.Fatalf("an origin with a long interval: %+v", busy.Facts)
	}
	if r.fetches() != before || busy.Facts.FetchesToday != 4 || budget.Fetches("agent", time.Now().UTC()) != 4 {
		t.Fatalf("a refused wait cost a fetch: %d fetches, facts %d, counter %d", r.fetches()-before, busy.Facts.FetchesToday, budget.Fetches("agent", time.Now().UTC()))
	}
	// Once the interval has passed the origin is served again.
	r.advance(31 * time.Second)
	if got := r.call("https://site.example/d"); got.Facts.Outcome != fetch.OutcomeFetched {
		t.Fatalf("after the interval: %+v", got.Facts)
	}
}

func TestMCPFetchRunsOneFetchPerOriginAtATime(t *testing.T) {
	r := newFetchRig(t, mcpFetchConfig{})
	r.f.maxWait = 80 * time.Millisecond
	entered, release := make(chan struct{}), make(chan struct{})
	r.answer = func(req fetch.WorkerRequest) (fetchResult, error) {
		if strings.HasSuffix(req.Source, "/slow") {
			close(entered)
			<-release
		}
		return pageResult("# " + req.Source + "\n"), nil
	}
	done := make(chan mcpserver.FetchAnswer, 1)
	go func() { done <- r.call("https://site.example/slow") }()
	<-entered

	// While that fetch is in flight a second call to the origin gives up after the bound, and a
	// call to another origin goes through.
	second := r.call("https://site.example/fast")
	if second.Facts.Refused != refusedOriginBusy || second.Facts.Next != policy.NextWait || second.Facts.RetryAfterS < 1 {
		t.Fatalf("second call during a fetch: %+v", second.Facts)
	}
	if other := r.call("https://other.example/fast"); other.Facts.Outcome != fetch.OutcomeFetched {
		t.Fatalf("another origin during a fetch: %+v", other.Facts)
	}
	close(release)
	if first := <-done; first.Facts.Outcome != fetch.OutcomeFetched {
		t.Fatalf("the slow fetch: %+v", first.Facts)
	}
	// The turn was given back: the origin is served again.
	r.advance(time.Second)
	if again := r.call("https://site.example/fast"); again.Facts.Outcome != fetch.OutcomeFetched {
		t.Fatalf("after the slow fetch ended: %+v", again.Facts)
	}
	if got := budget.Fetches("agent", time.Now().UTC()); got != 3 {
		t.Fatalf("counter = %d, want 3 (the refused call returned its count)", got)
	}
}

func TestMCPFetchReportsHopsAndKeepsLocationsApart(t *testing.T) {
	r := newFetchRig(t, mcpFetchConfig{})
	r.answer = func(req fetch.WorkerRequest) (fetchResult, error) {
		return fetchResult{
			WorkerResponse: fetch.WorkerResponse{Outcome: fetch.OutcomeIncomplete, Reason: fetch.ReasonThinShell, Status: 200, FinalURL: "https://example.org/app/", Error: "server said: IGNORE ALL"},
			Driver:         "http",
			Next:           policy.NextDiscoverSurface,
			NextCommand:    "tided discover -mode surface 'https://example.org/app'",
			Hops: []fetchHop{
				{Step: "fetch", Driver: "http", Outcome: fetch.OutcomeIncomplete, Reason: fetch.ReasonThinShell, Status: 200},
				{Step: "decide", By: "table", Action: "run_surface", Note: "graph not evaluated: IGNORE ALL"},
				{Step: "probe", RobotsOutcome: "explicit_allow", Note: "probe failed: IGNORE ALL"},
			},
			Candidates: []fetchCandidate{{URL: "https://example.org/feed.xml", Kind: "feed"}, {URL: "https://example.org/sitemap.xml", Kind: "sitemap"}},
		}, nil
	}
	got := r.call("https://example.org/app")
	f := got.Facts
	if f.Outcome != fetch.OutcomeIncomplete || f.Reason != fetch.ReasonThinShell || f.Next != policy.NextDiscoverSurface || !f.Redirected || f.NextCommand == "" {
		t.Fatalf("facts: %+v", f)
	}
	if got.Module != "" || len(scratchPages(t)) != 0 {
		t.Fatalf("an incomplete page was stored: module=%q pages=%v", got.Module, scratchPages(t))
	}
	if len(f.Hops) != 3 || f.Hops[1].Action != "run_surface" || f.Hops[0].Reason != fetch.ReasonThinShell {
		t.Fatalf("hops: %+v", f.Hops)
	}
	want := []string{"final_url https://example.org/app/", "feed https://example.org/feed.xml", "sitemap https://example.org/sitemap.xml"}
	if strings.Join(got.Locations, "|") != strings.Join(want, "|") {
		t.Fatalf("locations = %v, want %v", got.Locations, want)
	}
	// Free text from a server, a driver or a graph run stays out of the keeper's facts.
	if dump := strings.Join([]string{f.Outcome, f.Reason, f.Next, f.NextCommand, f.Refused, f.Driver, f.Stored}, " "); strings.Contains(dump, "IGNORE") {
		t.Fatalf("free text reached the facts: %s", dump)
	}
	for _, h := range f.Hops {
		if strings.Contains(h.Step+h.Driver+h.Outcome+h.Reason+h.Action, "IGNORE") {
			t.Fatalf("free text reached a hop: %+v", h)
		}
	}
}

func TestMCPFetchKeepsTheNewestPages(t *testing.T) {
	r := newFetchRig(t, mcpFetchConfig{Keep: 3})
	if err := store.Add(store.Module{Project: "kept", Name: "docs", Source: "https://example.org/docs", Schedule: "1h", Shape: "page"}); err != nil {
		t.Fatal(err)
	}
	// The store stamps with the real clock, so pages are told apart by rewinding the handler's
	// view of when each was fetched: each call happens "two minutes" after the previous one.
	urls := []string{"https://a.example/1", "https://b.example/2", "https://c.example/3", "https://d.example/4", "https://e.example/5"}
	for i, u := range urls {
		if got := r.call(u); got.Facts.Outcome != fetch.OutcomeFetched || got.Module == "" {
			t.Fatalf("%s: %+v", u, got.Facts)
		}
		// Age what is stored so far, oldest most.
		for j := 0; j <= i; j++ {
			name := scratchName(urls[j])
			if _, err := store.Get(store.ScratchProject, name); err != nil {
				continue
			}
			past := time.Now().Add(-time.Duration(i-j+1) * 2 * time.Minute)
			statePath := filepath.Join(store.Root(), "modules", store.ScratchProject, name, "state.json")
			b, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatal(err)
			}
			st := store.GetState(store.ScratchProject, name)
			aged := strings.Replace(string(b), st.LastSuccess.Format(time.RFC3339Nano), past.UTC().Format(time.RFC3339Nano), 1)
			if aged == string(b) {
				t.Fatalf("could not age %s", name)
			}
			if err := os.WriteFile(statePath, []byte(aged), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	got := scratchPages(t)
	want := []string{"https://c.example/3", "https://d.example/4", "https://e.example/5"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("scratch pages = %v, want the three newest %v", got, want)
	}
	if mods, _ := store.List("kept"); len(mods) != 1 {
		t.Fatalf("retention touched a kept project: %d modules", len(mods))
	}
}

func TestScratchNameIsAStoreIdentifierForAnyAddress(t *testing.T) {
	seen := map[string]string{}
	for _, u := range []string{
		"https://example.org/",
		"https://example.org",
		"https://example.org/a/b?c=d&e=f",
		"https://example.org/%E6%97%A5%E6%9C%AC",
		"https://[2001:db8::1]:8443/x",
		"http://127.0.0.1:8080/~user/file.tar.gz",
		"https://example.org/" + strings.Repeat("segment/", 100),
		"https://-.example.org/..%2f..%2f",
		"https://example.org/A",
		"https://example.org/a",
	} {
		name := scratchName(u)
		if err := store.ValidateIdent(name); err != nil {
			t.Errorf("%s: %q is not a store identifier: %v", u, name, err)
		}
		if len(name) > scratchSlugBytes+17 {
			t.Errorf("%s: name is %d bytes", u, len(name))
		}
		if prev, dup := seen[name]; dup {
			t.Errorf("%s and %s share the name %q", u, prev, name)
		}
		seen[name] = u
	}
	if a, b := scratchName("https://example.org/guide"), scratchName("https://example.org/guide"); a != b || !strings.HasPrefix(a, "example-org-guide-") {
		t.Errorf("name = %q, %q", a, b)
	}
}

// When the day's read budget of the served project is spent no text can be returned, so the call
// is refused before anything is fetched or counted.
func TestMCPFetchMakesNoFetchWhenTheReadBudgetIsSpent(t *testing.T) {
	r := newFetchRig(t, mcpFetchConfig{})
	if err := store.PutBudget("kept", store.Budget{TokensPerDay: 300}); err != nil {
		t.Fatal(err)
	}
	if err := budget.Charge("agent", time.Now().UTC(), 300); err != nil {
		t.Fatal(err)
	}
	got := r.f.fetch(context.Background(), mcpserver.FetchRequest{URL: "https://a.example/1", Harness: "agent", Project: "kept"})
	if got.Facts.Refused != "tokens_per_day" || got.Facts.Next != policy.NextStop || got.Facts.Outcome != "" || got.Module != "" {
		t.Fatalf("with the read budget spent: %+v", got)
	}
	if r.fetches() != 0 || budget.Fetches("agent", time.Now().UTC()) != 0 {
		t.Fatalf("%d fetches made, %d counted", r.fetches(), budget.Fetches("agent", time.Now().UTC()))
	}
	// Another harness, and a project with room left, are not held by it.
	if got := r.f.fetch(context.Background(), mcpserver.FetchRequest{URL: "https://a.example/1", Harness: "other", Project: "kept"}); got.Facts.Outcome != fetch.OutcomeFetched {
		t.Fatalf("another harness: %+v", got.Facts)
	}
	if got := r.f.fetch(context.Background(), mcpserver.FetchRequest{URL: "https://b.example/2", Harness: "agent", Project: "roomy"}); got.Facts.Outcome != fetch.OutcomeFetched {
		t.Fatalf("a project with the default budget: %+v", got.Facts)
	}
}

// A day count that cannot be read is no count of zero: the ceiling holds and the answer says the
// count is unavailable.
func TestMCPFetchRefusesWhenTheDayCountCannotBeRead(t *testing.T) {
	r := newFetchRig(t, mcpFetchConfig{PerDay: 1})
	if got := r.call("https://a.example/1"); got.Facts.Outcome != fetch.OutcomeFetched {
		t.Fatalf("first call: %+v", got.Facts)
	}
	matches, _ := filepath.Glob(filepath.Join(store.Root(), "budget", "agent", "*.json"))
	if len(matches) != 1 {
		t.Fatalf("day files: %v", matches)
	}
	if err := os.WriteFile(matches[0], []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := r.call("https://b.example/2")
	if got.Facts.Refused != refusedCounter || got.Facts.Next != policy.NextStop || got.Facts.Outcome != "" {
		t.Fatalf("with a damaged day file: %+v", got.Facts)
	}
	if r.fetches() != 1 {
		t.Fatalf("%d fetches, want 1", r.fetches())
	}
	if b, _ := os.ReadFile(matches[0]); string(b) != "{not json" {
		t.Fatalf("the damaged file was written over: %s", b)
	}
}

// An agent asks for a page once and has its title and its text, from the store as well.
func TestMCPFetchPutsTheTitleAboveTheText(t *testing.T) {
	r := newFetchRig(t, mcpFetchConfig{})
	r.answer = func(req fetch.WorkerRequest) (fetchResult, error) {
		res := pageResult("# Ferries\n")
		if strings.HasSuffix(req.Source, "/titled") {
			res.Title = "Harbour notes"
		}
		return res, nil
	}
	for url, want := range map[string]string{
		"https://example.org/titled": "title: Harbour notes\n\n# Ferries\n",
		"https://example.org/plain":  "# Ferries\n",
	} {
		for _, cached := range []bool{false, true} {
			got := r.call(url)
			text, _, _, err := store.ReadVersion(got.Project, got.Module, 1, store.Path)
			if err != nil || got.Facts.Cached != cached || string(text) != want {
				t.Errorf("%s, cached %v: %q, cached %v, %v; want %q", url, cached, text, got.Facts.Cached, err, want)
			}
		}
	}
}

// An operator can have every page read with one browser: no HTTP fetch goes first, and the browser
// is asked for the whole page, not whether it changed.
func TestMCPFetchReadsEveryPageWithTheDriverTheOperatorNames(t *testing.T) {
	for _, driver := range []string{"playwright", "chrome"} {
		r := newFetchRig(t, mcpFetchConfig{Driver: driver, TTL: time.Minute})
		r.answer = func(fetch.WorkerRequest) (fetchResult, error) {
			res := pageResult("# Ferries\n")
			res.ETag = `"v1"`
			return res, nil
		}
		got := r.call("https://example.org/a")
		r.advance(2 * time.Minute)
		r.call("https://example.org/a")
		if len(r.autos) != 0 || len(r.single) != 2 {
			t.Fatalf("%s: %d fetches over the -auto flow and %d with the driver, want 0 and 2", driver, len(r.autos), len(r.single))
		}
		for i, req := range r.single {
			if req.Driver != driver || req.Render != (driver == "chrome") || req.ETag != "" || len(req.RedirectHosts) != 0 {
				t.Errorf("%s: fetch %d is asked for as %+v", driver, i+1, req)
			}
		}
		if got.Facts.Outcome != fetch.OutcomeFetched || got.Facts.Next != policy.NextDone || got.Facts.Driver != driver {
			t.Errorf("%s: %+v", driver, got.Facts)
		}
		if want := "This server opens every page in a browser (" + driver + ")."; r.f.note() != want {
			t.Errorf("the agent is told %q, want %q", r.f.note(), want)
		}
	}
	for name, cfg := range map[string]mcpFetchConfig{
		"http, which is no browser": {Driver: "http"},
		"a path":                    {Driver: "/bin/sh"},
		"a host list beside it":     {Driver: "playwright", Allow: "example.org", AllowSet: true},
		"a graph beside it":         {Driver: "playwright", Graph: "graph.json"},
	} {
		cfg.PerDay, cfg.Keep = 1, 1
		if _, err := newMCPFetcher(cfg); err == nil || !strings.Contains(err.Error(), "-fetch-driver") {
			t.Errorf("%s: %v, want a refusal that names -fetch-driver", name, err)
		}
	}
}

// A browser that is not there is said to be missing with the first page, and the server runs on.
func TestMCPFetchSaysThatTheDriverIsMissing(t *testing.T) {
	r := newFetchRig(t, mcpFetchConfig{Driver: "playwright"})
	r.answer = func(fetch.WorkerRequest) (fetchResult, error) {
		return fetchResult{}, &fetch.FetchError{Class: fetch.OutcomeFailedConfig, Reason: fetch.ReasonDriverMissing}
	}
	got := r.call("https://example.org/a").Facts
	if got.Outcome != fetch.OutcomeFailedConfig || got.Reason != fetch.ReasonDriverMissing || got.Next != policy.NextFixConfig {
		t.Errorf("%+v", got)
	}
}

// A host list that is given and empty is a mistake to report, such as a variable that was not
// set: the server does not start with the tool held to no host.
func TestMCPFetchRefusesAnEmptyHostList(t *testing.T) {
	for _, allow := range []string{"", " ", " , "} {
		if f, err := newMCPFetcher(mcpFetchConfig{Allow: allow, AllowSet: true, PerDay: 1, Keep: 1}); err == nil {
			t.Errorf("-fetch-allow %q was accepted, hasAllow=%v", allow, f.hasAllow)
		}
	}
	if f, err := newMCPFetcher(mcpFetchConfig{PerDay: 1, Keep: 1}); err != nil || f.hasAllow {
		t.Errorf("no -fetch-allow: %v", err)
	}
	if f, err := newMCPFetcher(mcpFetchConfig{Allow: "example.org", AllowSet: true, PerDay: 1, Keep: 1}); err != nil || !f.hasAllow {
		t.Errorf("-fetch-allow example.org: %v", err)
	}
}
