package fetch

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tided-io/tided/internal/netguard"
)

// stubPrecheck replaces the built-in precheck child with an in-process runner for one test.
func stubPrecheck(t *testing.T, fn func(ctx context.Context, req WorkerRequest) (WorkerResponse, error)) {
	t.Helper()
	StubPrecheck(t, fn)
}

// allowAllPrecheck answers every precheck with an explicit allow and counts the calls.
func allowAllPrecheck(t *testing.T) *atomic.Int64 {
	t.Helper()
	var calls atomic.Int64
	stubPrecheck(t, func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
		calls.Add(1)
		return WorkerResponse{Robots: &RobotsVerdict{Origin: req.Source, Allowed: true, Outcome: RobotsOutcomeExplicitAllow, Status: 200}}, nil
	})
	return &calls
}

// clientPrecheck routes prechecks through a test Client so the real RobotsInfo code answers them.
func clientPrecheck(t *testing.T, c *Client) *atomic.Int64 {
	t.Helper()
	var calls atomic.Int64
	stubPrecheck(t, func(ctx context.Context, req WorkerRequest) (WorkerResponse, error) {
		calls.Add(1)
		// What the keeper does with a precheck child's answer: a failure comes back typed.
		resp := normalizeResponse(ExecuteWorkerWithClient(ctx, c, WorkerRequest{Source: req.Source, Precheck: true}))
		if resp.Error != "" {
			return resp, ErrorFromResponse(resp)
		}
		return resp, nil
	})
	return &calls
}

// recordingDriver writes a POSIX fixture driver that appends one line per start to a log file
// and returns a one-file response.
func recordingDriver(t *testing.T) (bin, logPath string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture driver")
	}
	dir := t.TempDir()
	logPath = filepath.Join(dir, "starts.log")
	bin = filepath.Join(dir, "fake-driver.sh")
	script := "#!/bin/sh\nset -eu\ncat >/dev/null\necho started >> '" + logPath + "'\n" +
		`printf '{"files":[{"path":"index","content":"b2s=","mime_type":"text/plain"}],"final_url":"https://example.org/","content_type":"text/plain","raw_bytes":2}'` + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, logPath
}

func driverStarts(t *testing.T, logPath string) int {
	t.Helper()
	b, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "started")
}

func freshPacer(t *testing.T) *[]time.Duration {
	t.Helper()
	prev := keeperPacer
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	var sleeps []time.Duration
	keeperPacer = &originPacer{
		now: func() time.Time { return now },
		sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			now = now.Add(d)
			return nil
		},
	}
	t.Cleanup(func() { keeperPacer = prev })
	return &sleeps
}

func TestParseRobotsOptOut(t *testing.T) {
	opt, err := ParseRobotsOptOut(" Example.org , *.docs.example.net,192.0.2.7 ")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	for host, want := range map[string]bool{
		"example.org":          true,
		"EXAMPLE.ORG":          true,
		"example.org.":         true,
		"www.example.org":      false,
		"a.docs.example.net":   true,
		"docs.example.net":     false,
		"xdocs.example.net":    false,
		"192.0.2.7":            true,
		"192.0.2.8":            false,
		"":                     false,
		"notexample.org":       false,
		"example.org.evil.com": false,
	} {
		if got := opt.Matches(host); got != want {
			t.Errorf("Matches(%q) = %v, want %v", host, got, want)
		}
	}
	all, err := ParseRobotsOptOut("*")
	if err != nil || !all.Matches("anything.example") || all.Empty() {
		t.Fatalf("wildcard: err=%v opt=%+v", err, all)
	}
	if empty, err := ParseRobotsOptOut("  "); err != nil || !empty.Empty() || empty.Matches("example.org") {
		t.Fatalf("empty: err=%v opt=%+v", err, empty)
	}
	for _, bad := range []string{
		"https://example.org", "example.org/path", "example.org:8443", "exa mple.org",
		"example..org", "*.", "*example.org", "example.org,,other.org", "-example.org", "*.*.example.org",
		"example.org,", ",example.org",
		// A wildcard or a dotted number that would read as a range of addresses.
		"*.0.0.1", "*.2.7", "*.168.192", "1.2.3", "999.1.1.1", "example.123",
		// A name outside ASCII is written in its punycode form.
		"bücher.example", "*.müller.example",
	} {
		if got, err := ParseRobotsOptOut(bad); err == nil || !got.Empty() {
			t.Errorf("ParseRobotsOptOut(%q) = %+v, %v; want an error and an empty list", bad, got, err)
		}
	}
}

// Addresses are compared as addresses, names in ASCII, and a wildcard never covers an IP literal.
// Every case here errs toward enforcing robots.txt when two spellings disagree.
func TestRobotsOptOutMatchesOneSpellingOfAHost(t *testing.T) {
	opt, err := ParseRobotsOptOut("[2001:DB8::1], ::ffff:192.0.2.9, xn--bcher-kva.example, *.XN--mller-kva.example, example.org., *.example.net.")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	for host, want := range map[string]bool{
		"2001:db8::1":                true,
		"[2001:db8::1]":              true,
		"2001:0db8:0:0:0:0:0:1":      true,
		"2001:db8::2":                false,
		"192.0.2.9":                  true, // the IPv4 address its mapped form names
		"::ffff:192.0.2.9":           true,
		"192.0.2.10":                 false,
		"xn--bcher-kva.example":      true,
		"XN--BCHER-KVA.example":      true,
		"bücher.example":             false, // a Unicode spelling matches no entry: robots.txt stays enforced
		"bucher.example":             false,
		"shop.xn--mller-kva.example": true,
		"xn--mller-kva.example":      false,
		"example.org":                true,
		"example.org.":               true,
		"a.example.net":              true,
		"a.example.net.":             true,
		"example.net":                false,
	} {
		if got := opt.Matches(host); got != want {
			t.Errorf("Matches(%q) = %v, want %v", host, got, want)
		}
	}
	// A wildcard list holds no address, so no IP literal matches it, in any spelling.
	wild, err := ParseRobotsOptOut("*.example.org, *.internal")
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"127.0.0.1", "10.0.0.1", "::1", "[::1]", "169.254.169.254", "1.example.org.0.0.1"} {
		if wild.Matches(host) {
			t.Errorf("a wildcard list matched the address %q", host)
		}
	}
}

func TestCheckRobotsOptOutSkipsRequestAndMarksFetch(t *testing.T) {
	var robotsHits atomic.Int64
	c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/robots.txt" {
			robotsHits.Add(1)
			return textResponse(200, "text/plain", "User-agent: *\nDisallow: /private/\n"), nil
		}
		return textResponse(200, "text/html", "<html><body><main><p>kept page body text</p></main></body></html>"), nil
	})

	// Enforced: the disallowed path is refused and the response carries no policy mark.
	resp := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.org/private/a", Shape: "page"})
	if !strings.Contains(resp.Error, "disallowed by robots.txt") || resp.RobotsPolicy != "" {
		t.Fatalf("enforced fetch: error=%q policy=%q", resp.Error, resp.RobotsPolicy)
	}
	if robotsHits.Load() != 1 {
		t.Fatalf("robots.txt requests = %d, want 1", robotsHits.Load())
	}

	// Opted out: no robots.txt request for that host, the fetch succeeds and is marked.
	opt, err := ParseRobotsOptOut("optout.example")
	if err != nil {
		t.Fatal(err)
	}
	c.RobotsOptOut = opt
	before := robotsHits.Load()
	resp = ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://optout.example/private/a", Shape: "page"})
	if resp.Error != "" || resp.RobotsPolicy != RobotsPolicyOptOut || len(resp.Files) == 0 {
		t.Fatalf("opted-out fetch: error=%q policy=%q files=%d", resp.Error, resp.RobotsPolicy, len(resp.Files))
	}
	if robotsHits.Load() != before {
		t.Fatalf("opted-out fetch requested robots.txt %d time(s)", robotsHits.Load()-before)
	}

	// A host outside the list is still enforced by the same client, and its response is unmarked.
	resp = ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.org/private/b", Shape: "page"})
	if !strings.Contains(resp.Error, "disallowed by robots.txt") || resp.RobotsPolicy != "" {
		t.Fatalf("non-listed host: error=%q policy=%q", resp.Error, resp.RobotsPolicy)
	}
}

func TestPrecheckReportsVerdictWithoutFetchingSource(t *testing.T) {
	var pageHits atomic.Int64
	c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/robots.txt" {
			return textResponse(200, "text/plain", "User-agent: *\nDisallow: /private/\nCrawl-delay: 2\n"), nil
		}
		pageHits.Add(1)
		return textResponse(200, "text/html", "<html></html>"), nil
	})
	allowed := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.org/open", Precheck: true})
	if allowed.Error != "" || allowed.Robots == nil || !allowed.Robots.Allowed ||
		allowed.Robots.Outcome != RobotsOutcomeExplicitAllow || allowed.Robots.CrawlDelayMS != 2000 || len(allowed.Files) != 0 {
		t.Fatalf("allowed precheck: %+v robots=%+v", allowed, allowed.Robots)
	}
	denied := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.org/private/x", Precheck: true})
	if denied.Error != "" || denied.Robots == nil || denied.Robots.Allowed || denied.Robots.Outcome != RobotsOutcomeExplicitDisallow {
		t.Fatalf("denied precheck: %+v robots=%+v", denied, denied.Robots)
	}
	if pageHits.Load() != 0 {
		t.Fatalf("precheck fetched the source %d time(s)", pageHits.Load())
	}

	// Under opt-out the report still says what robots.txt says, and the effective answer is allow.
	opt, _ := ParseRobotsOptOut("example.org")
	c.RobotsOptOut = opt
	marked := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.org/private/x", Precheck: true})
	if marked.Robots == nil || !marked.Robots.Allowed || marked.Robots.Outcome != RobotsOutcomeExplicitDisallow ||
		marked.Robots.Policy != RobotsPolicyOptOut || marked.Robots.CrawlDelayMS != 0 {
		t.Fatalf("opted-out precheck: %+v", marked.Robots)
	}
}

func TestGateRefusesDisallowedSourceBeforeDriverStarts(t *testing.T) {
	drv, logPath := recordingDriver(t)
	t.Setenv("TIDED_DRIVER_GATEDEMO", drv)
	freshPacer(t)
	c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/robots.txt" {
			return textResponse(200, "text/plain", "User-agent: *\nDisallow: /private/\n"), nil
		}
		return textResponse(200, "text/html", "<html></html>"), nil
	})
	calls := clientPrecheck(t, c)

	_, err := RunWorker(context.Background(), "", WorkerRequest{Source: "https://example.org/private/x", Shape: "page", Driver: "gatedemo"})
	if err == nil || !strings.Contains(err.Error(), "https://example.org/private/x: disallowed by robots.txt") {
		t.Fatalf("disallowed source: err = %v", err)
	}
	if n := driverStarts(t, logPath); n != 0 {
		t.Fatalf("driver started %d time(s) for a disallowed source", n)
	}

	resp, err := RunWorker(context.Background(), "", WorkerRequest{Source: "https://example.org/open", Shape: "page", Driver: "gatedemo"})
	if err != nil || len(resp.Files) != 1 || resp.RobotsPolicy != "" {
		t.Fatalf("allowed source: err=%v files=%d policy=%q", err, len(resp.Files), resp.RobotsPolicy)
	}
	if n := driverStarts(t, logPath); n != 1 {
		t.Fatalf("driver starts = %d, want 1", n)
	}
	if calls.Load() != 2 {
		t.Fatalf("prechecks = %d, want 2", calls.Load())
	}
}

func TestGateFailsClosedWhenRobotsUnreachable(t *testing.T) {
	drv, logPath := recordingDriver(t)
	t.Setenv("TIDED_DRIVER_GATEDEMO", drv)
	freshPacer(t)
	c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
		return textResponse(403, "text/html", "<html>challenge</html>"), nil
	})
	clientPrecheck(t, c)
	_, err := RunWorker(context.Background(), "", WorkerRequest{Source: "https://example.org/open", Shape: "page", Driver: "gatedemo"})
	if err == nil || !strings.Contains(err.Error(), "robots check") {
		t.Fatalf("unreachable robots.txt: err = %v", err)
	}
	if n := driverStarts(t, logPath); n != 0 {
		t.Fatalf("driver started %d time(s) with robots.txt unreachable", n)
	}
}

// A robots.txt the keeper could not read for an external driver is the same typed failure the
// built-in fetch reports, so no caller takes it for an unknown error and tries another driver.
func TestGateTypesARobotsFailureLikeTheBuiltInFetch(t *testing.T) {
	drv, logPath := recordingDriver(t)
	t.Setenv("TIDED_DRIVER_GATEDEMO", drv)
	for _, tc := range []struct {
		name   string
		robots func() (*http.Response, error)
	}{
		{"403", func() (*http.Response, error) { return textResponse(403, "text/html", "<html>challenge</html>"), nil }},
		{"401", func() (*http.Response, error) { return textResponse(401, "text/plain", "sign in"), nil }},
		{"503", func() (*http.Response, error) { return textResponse(503, "text/plain", "unavailable"), nil }},
		{"crawl-delay over the limit", func() (*http.Response, error) {
			return textResponse(200, "text/plain", "User-agent: *\nCrawl-delay: 120\n"), nil
		}},
		{"network failure", func() (*http.Response, error) { return nil, errors.New("connection reset by peer") }},
	} {
		freshPacer(t)
		c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/robots.txt" {
				return tc.robots()
			}
			return textResponse(200, "text/html", "<html><body>page</body></html>"), nil
		})
		clientPrecheck(t, c)
		_, _, _, builtInErr := c.Fetch(context.Background(), "https://example.org/open", 0)
		wantClass, wantReason, wantStatus, _ := ClassifyError(builtInErr)
		if builtInErr == nil || wantReason == ReasonUnclassified {
			t.Fatalf("%s: the built-in fetch must fail with a typed robots failure, got %v (%s)", tc.name, builtInErr, wantReason)
		}
		_, err := RunWorker(context.Background(), "", WorkerRequest{Source: "https://example.org/open", Shape: "page", Driver: "gatedemo"})
		class, reason, status, _ := ClassifyError(err)
		if err == nil || class != wantClass || reason != wantReason || status != wantStatus {
			t.Errorf("%s: external driver gate: class=%q reason=%q status=%d err=%v; built-in fetch: class=%q reason=%q status=%d",
				tc.name, class, reason, status, err, wantClass, wantReason, wantStatus)
		}
	}
	if n := driverStarts(t, logPath); n != 0 {
		t.Fatalf("driver started %d time(s) with robots.txt unreadable", n)
	}
}

func TestGateOptOutSkipsPrecheckAndMarksResponse(t *testing.T) {
	drv, logPath := recordingDriver(t)
	t.Setenv("TIDED_DRIVER_GATEDEMO", drv)
	freshPacer(t)
	calls := allowAllPrecheck(t)

	t.Setenv(RobotsOptOutEnv, "*.example.org")
	resp, err := RunWorker(context.Background(), "", WorkerRequest{Source: "https://docs.example.org/private/x", Shape: "page", Driver: "gatedemo"})
	if err != nil || resp.RobotsPolicy != RobotsPolicyOptOut || len(resp.Files) != 1 {
		t.Fatalf("opted-out dispatch: err=%v policy=%q files=%d", err, resp.RobotsPolicy, len(resp.Files))
	}
	if calls.Load() != 0 {
		t.Fatalf("opted-out dispatch ran %d precheck(s)", calls.Load())
	}
	// The apex is not covered by "*.example.org": it is prechecked and unmarked.
	resp, err = RunWorker(context.Background(), "", WorkerRequest{Source: "https://example.org/open", Shape: "page", Driver: "gatedemo"})
	if err != nil || resp.RobotsPolicy != "" || calls.Load() != 1 {
		t.Fatalf("apex dispatch: err=%v policy=%q prechecks=%d", err, resp.RobotsPolicy, calls.Load())
	}
	if n := driverStarts(t, logPath); n != 2 {
		t.Fatalf("driver starts = %d, want 2", n)
	}
}

func TestInvalidOptOutFailsClosedForEveryDriver(t *testing.T) {
	drv, logPath := recordingDriver(t)
	t.Setenv("TIDED_DRIVER_GATEDEMO", drv)
	freshPacer(t)
	calls := allowAllPrecheck(t)
	t.Setenv(RobotsOptOutEnv, "https://example.org")

	for _, req := range []WorkerRequest{
		{Source: "https://example.org/open", Shape: "page", Driver: "gatedemo"},
		{Source: "https://example.org/open", Shape: "page"},
	} {
		_, err := RunWorker(context.Background(), "", req)
		if err == nil || !strings.Contains(err.Error(), RobotsOptOutEnv+": invalid entry") {
			t.Fatalf("driver %q: err = %v", req.Driver, err)
		}
	}
	if _, err := (&WorkerPool{}).Do(context.Background(), WorkerRequest{Source: "https://example.org/open", Shape: "page"}); err == nil ||
		!strings.Contains(err.Error(), RobotsOptOutEnv+": invalid entry") {
		t.Fatalf("pool: err = %v", err)
	}
	if n := driverStarts(t, logPath); n != 0 || calls.Load() != 0 {
		t.Fatalf("invalid opt-out still dispatched: starts=%d prechecks=%d", n, calls.Load())
	}
	// A worker child handed the same invalid value fetches nothing.
	if c, err := NewWorkerClient(); err == nil || c != nil {
		t.Fatalf("NewWorkerClient accepted an invalid value: %+v, %v", c, err)
	}
	resp := ExecuteWorker(context.Background(), WorkerRequest{Source: "https://example.org/open", Shape: "page"})
	if resp.Outcome != OutcomeFailedConfig || !strings.Contains(resp.Error, RobotsOptOutEnv+": invalid entry") {
		t.Fatalf("worker with an invalid opt-out: %+v", resp)
	}
}

// The opt-out changes what a fetch does in one place, a worker process. A client the keeper
// builds in its own process (the corridor check, relocation recovery, the package-level client)
// enforces robots.txt for every host whatever the variable holds.
// What a driver returns is a claim. A status of 400 or more is that failure whatever outcome the
// driver wrote beside it, and a success with no file is a failure, so neither replaces a stored
// version.
func TestDriverResponseIsHeldToItsStatusAndFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture driver")
	}
	file := `"files":[{"path":"index","content":"cGFnZQ==","mime_type":"text/plain"}]`
	for _, tc := range []struct {
		name, answer           string
		wantOK                 bool
		wantClass, wantReason  string
		wantStatus, wantRetryS int
	}{
		{"a page", `{` + file + `,"status":200,"outcome":"fetched"}`, true, "", "", 0, 0},
		{"a page with no status", `{` + file + `}`, true, "", "", 0, 0},
		{"fetched beside a 404", `{` + file + `,"status":404,"outcome":"fetched"}`, false, OutcomeFailedPermanent, ReasonNotFound, 404, 0},
		{"fetched beside a 403", `{` + file + `,"status":403}`, false, OutcomeFailedPermanent, ReasonForbidden, 403, 0},
		{"a 429 with a wait", `{` + file + `,"status":429,"retry_after_s":30}`, false, OutcomeFailedRetryable, ReasonRateLimited, 429, 30},
		{"a wait past the limit", `{` + file + `,"status":503,"retry_after_s":2000000000}`, false, OutcomeFailedRetryable, ReasonServerError, 503, maxRetryAfterS},
		{"an empty object", `{}`, false, OutcomeFailedRetryable, ReasonUnclassified, 0, 0},
		{"fetched with no file", `{"outcome":"fetched","status":200}`, false, OutcomeFailedRetryable, ReasonUnclassified, 200, 0},
	} {
		dir := t.TempDir()
		answer := filepath.Join(dir, "answer.json")
		if err := os.WriteFile(answer, []byte(tc.answer), 0o600); err != nil {
			t.Fatal(err)
		}
		drv := filepath.Join(dir, "driver.sh")
		if err := os.WriteFile(drv, []byte("#!/bin/sh\ncat >/dev/null\ncat '"+answer+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TIDED_DRIVER_GATEDEMO", drv)
		freshPacer(t)
		allowAllPrecheck(t)
		resp, err := RunWorker(context.Background(), "", WorkerRequest{Source: "https://example.org/a", Shape: "page", Driver: "gatedemo"})
		if tc.wantOK {
			if err != nil || len(resp.Files) != 1 {
				t.Errorf("%s: err=%v files=%d, want the page", tc.name, err, len(resp.Files))
			}
			continue
		}
		class, reason, status, retry := ClassifyError(err)
		if err == nil || class != tc.wantClass || reason != tc.wantReason || status != tc.wantStatus || retry != tc.wantRetryS || len(resp.Files) != 0 {
			t.Errorf("%s: class=%q reason=%q status=%d retry=%d files=%d err=%v; want %s / %s / %d / %d and no file",
				tc.name, class, reason, status, retry, len(resp.Files), err, tc.wantClass, tc.wantReason, tc.wantStatus, tc.wantRetryS)
		}
	}
}

// A robots.txt file is read for its rules whatever Content-Type the server puts on it. Only a body
// that is an HTML page, the catch-all or challenge page some sites answer with, is read as no file.
func TestRobotsRulesAreReadWhateverTheContentType(t *testing.T) {
	const rules = "User-agent: *\nDisallow: /private/\n"
	for _, tc := range []struct {
		name, contentType, body string
		wantRefusal             bool
	}{
		{"text/plain", "text/plain", rules, true},
		{"labelled text/html", "text/html; charset=utf-8", rules, true},
		{"no label", "", rules, true},
		{"byte order mark and an html label", "text/html", "\ufeff" + rules, true},
		{"an html page", "text/html", "<!doctype html><html><body>Disallow: /private/</body></html>", false},
		{"an html page with no label", "", "<html><body>not found</body></html>", false},
		{"an html fragment under an html label", "text/html", "<div>Just a moment...</div>", false},
	} {
		c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/robots.txt" {
				return textResponse(200, tc.contentType, tc.body), nil
			}
			return textResponse(200, "text/html", "<html><body>page</body></html>"), nil
		})
		_, _, _, err := c.Fetch(context.Background(), "https://example.org/private/x", 0)
		_, reason, _, _ := ClassifyError(err)
		if refused := err != nil && reason == ReasonRobotsDisallow; refused != tc.wantRefusal {
			t.Errorf("%s: refused=%v (err=%v), want %v", tc.name, refused, err, tc.wantRefusal)
		}
		rep, _ := c.RobotsInfo(context.Background(), "https://example.org/private/x")
		if html := rep.Outcome == RobotsOutcomeHTMLNonRobots; html == tc.wantRefusal {
			t.Errorf("%s: robots outcome = %q", tc.name, rep.Outcome)
		}
	}
}

// A driver opens the URL it is given with its own client. The keeper hands it a host in ASCII
// only, so a host that some client maps to loopback, to a metadata address or to an internal name
// is refused whether or not the operator opted the host out of robots.txt.
func TestGateRefusesHostsADriverWouldReadDifferently(t *testing.T) {
	drv, logPath := recordingDriver(t)
	t.Setenv("TIDED_DRIVER_GATEDEMO", drv)
	for _, optOut := range []string{"", "*"} {
		freshPacer(t)
		calls := allowAllPrecheck(t)
		t.Setenv(RobotsOptOutEnv, optOut)
		for _, src := range []string{
			"http://\u2460\u2461\u2466.0.0.1:8500/x",                                 // circled digits: 127.0.0.1 after mapping
			"http://\uff11\uff16\uff19.\uff12\uff15\uff14.169.254/latest/meta-data/", // fullwidth digits
			"http://\uff4cocalhost/x",                                                // fullwidth l
			"http://loc\u00adalhost/x",                                               // soft hyphen
			"http://db.\u24d8nternal/x",                                              // circled i
			"http://169.254.169.254\uff0e/x",                                         // fullwidth full stop
			"http://127.0.0.1\u3002/x",                                               // ideographic full stop
			"http://0x7f.0x.0x.1/x",                                                  // a bare 0x is zero
			"http://0x.0x.0x.0x/x",
			"http://127.0.0.1/x",
			"http://localhost./x",
			"http://169.254.169.254:80/x",
		} {
			_, err := RunWorker(context.Background(), "", WorkerRequest{Source: src, Shape: "page", Driver: "gatedemo"})
			if err == nil {
				t.Errorf("opt-out %q: a driver was started for %q", optOut, src)
			}
		}
		if n := driverStarts(t, logPath); n != 0 || calls.Load() != 0 {
			t.Fatalf("opt-out %q: driver starts=%d prechecks=%d, want none", optOut, n, calls.Load())
		}
	}
}

// With the robots.txt request skipped, nothing else would resolve the name. The keeper resolves it
// and refuses a name that points at an address the network policy blocks.
func TestGateResolvesAHostTheOperatorOptedOut(t *testing.T) {
	drv, logPath := recordingDriver(t)
	t.Setenv("TIDED_DRIVER_GATEDEMO", drv)
	freshPacer(t)
	t.Setenv(RobotsOptOutEnv, "*.example")
	var asked []string
	prev := lookupDispatchHost
	t.Cleanup(func() { lookupDispatchHost = prev })
	lookupDispatchHost = func(_ context.Context, host string) error {
		asked = append(asked, host)
		if host == "inside.example" {
			return errors.New("netguard: host \"inside.example\" resolved to blocked address")
		}
		return nil
	}
	if _, err := RunWorker(context.Background(), "", WorkerRequest{Source: "https://inside.example/x", Shape: "page", Driver: "gatedemo"}); err == nil || !strings.Contains(err.Error(), "blocked address") {
		t.Fatalf("a name that resolves to a blocked address: err = %v", err)
	}
	if n := driverStarts(t, logPath); n != 0 {
		t.Fatalf("driver started %d time(s) for a name that resolves inside", n)
	}
	resp, err := RunWorker(context.Background(), "", WorkerRequest{Source: "https://outside.example/x", Shape: "page", Driver: "gatedemo"})
	if err != nil || resp.RobotsPolicy != RobotsPolicyOptOut || driverStarts(t, logPath) != 1 {
		t.Fatalf("a name that resolves outside: err=%v policy=%q starts=%d", err, resp.RobotsPolicy, driverStarts(t, logPath))
	}
	if strings.Join(asked, " ") != "inside.example outside.example" {
		t.Fatalf("names resolved: %q", asked)
	}
}

// One origin has one pacing clock however its address is spelled.
func TestGateKeysAnOriginOneWay(t *testing.T) {
	for _, src := range []string{
		"https://example.org/a", "https://example.org:443/a", "https://example.org:0443/a",
		"https://example.org:/a", "https://example.org./a", "HTTPS://EXAMPLE.ORG/a",
	} {
		u, err := parseWebURL(src)
		if err != nil || originOf(u) != "https://example.org" {
			t.Errorf("%s: origin = %q, %v; want https://example.org", src, originOf(u), err)
		}
	}
	u, err := parseWebURL("http://example.org:8080/a")
	if err != nil || originOf(u) != "http://example.org:8080" {
		t.Errorf("a port that is not the default: origin = %q, %v", originOf(u), err)
	}
	if u, err := parseWebURL("http://[2001:DB8::1]:80/a"); err != nil || originOf(u) != "http://[2001:db8::1]" {
		t.Errorf("an IPv6 literal: origin = %q, %v", originOf(u), err)
	}
	if _, err := parseWebURL("http://example.org:99999/a"); err == nil {
		t.Error("a port over 65535 was accepted")
	}
}

// What the keeper refuses before it starts any worker is wrong on this machine or in this
// request: it is failed_config with a reason, never the retryable unknown a caller would retry or
// hand to another driver.
func TestKeeperTypesWhatItRefusesBeforeAnyWorkerRuns(t *testing.T) {
	drv, logPath := recordingDriver(t)
	t.Setenv("TIDED_DRIVER_GATEDEMO", drv)
	freshPacer(t)
	calls := allowAllPrecheck(t)
	// A name that never resolves: were a refusal to regress, the request would end at the resolver.
	const src = "https://example.invalid/open"
	for _, tc := range []struct {
		name string
		req  WorkerRequest
	}{
		{"shape the worker does not have", WorkerRequest{Source: src, Shape: "nosuchshape"}},
		{"reader name outside the slug form", WorkerRequest{Source: src, Shape: "raw", Reader: "Not A Slug"}},
		{"reader that is not installed", WorkerRequest{Source: src, Shape: "raw", Reader: "absentreader"}},
		{"reader beside an external driver", WorkerRequest{Source: src, Shape: "raw", Reader: "csv", Driver: "gatedemo"}},
		{"parser module the worker does not have", WorkerRequest{Source: src, Shape: "components", Parsers: []string{"bogus"}}},
		{"capture mode the worker does not have", WorkerRequest{Source: src, Shape: "page", Capture: "hologram"}},
		{"driver name outside the slug form", WorkerRequest{Source: src, Shape: "page", Driver: "Not A Driver"}},
	} {
		for runner, run := range map[string]func(WorkerRequest) (WorkerResponse, error){
			"RunWorker": func(r WorkerRequest) (WorkerResponse, error) { return RunWorker(context.Background(), "", r) },
			"pool":      func(r WorkerRequest) (WorkerResponse, error) { return (&WorkerPool{}).Do(context.Background(), r) },
			"worker": func(r WorkerRequest) (WorkerResponse, error) {
				return responseAndError(ExecuteWorker(context.Background(), r))
			},
		} {
			if runner == "worker" && tc.req.Reader == "absentreader" {
				continue // the keeper resolves a reader's binary; a worker is handed the path
			}
			_, err := run(tc.req)
			class, reason, _, _ := ClassifyError(err)
			if err == nil || class != OutcomeFailedConfig || reason != ReasonInvalidRequest {
				t.Errorf("%s via %s: class=%q reason=%q err=%v, want failed_config / invalid_request", tc.name, runner, class, reason, err)
			}
		}
	}
	t.Setenv(RobotsOptOutEnv, "https://example.invalid")
	for runner, run := range map[string]func() error{
		"RunWorker": func() error {
			_, err := RunWorker(context.Background(), "", WorkerRequest{Source: src, Shape: "page"})
			return err
		},
		"pool": func() error {
			_, err := (&WorkerPool{}).Do(context.Background(), WorkerRequest{Source: src, Shape: "page"})
			return err
		},
	} {
		err := run()
		if class, reason, _, _ := ClassifyError(err); err == nil || class != OutcomeFailedConfig || reason != ReasonInvalidRequest {
			t.Errorf("invalid opt-out list via %s: class=%q reason=%q err=%v, want failed_config / invalid_request", runner, class, reason, err)
		}
	}
	if n := driverStarts(t, logPath); n != 0 || calls.Load() != 0 {
		t.Fatalf("a refused request still reached the network side: driver starts=%d prechecks=%d", n, calls.Load())
	}
}

// responseAndError reads a worker response the way the keeper does.
func responseAndError(resp WorkerResponse) (WorkerResponse, error) {
	resp = normalizeResponse(resp)
	if resp.Error != "" {
		return resp, ErrorFromResponse(resp)
	}
	return resp, nil
}

func TestOnlyWorkerClientsApplyTheOptOut(t *testing.T) {
	t.Setenv(RobotsOptOutEnv, "*")
	if c := NewClient(); !c.RobotsOptOut.Empty() {
		t.Fatalf("NewClient applied the opt-out: %+v", c.RobotsOptOut)
	}
	if c := NewClientWithPolicy(netguard.DefaultPolicy()); !c.RobotsOptOut.Empty() {
		t.Fatalf("NewClientWithPolicy applied the opt-out: %+v", c.RobotsOptOut)
	}
	if !DefaultClient.RobotsOptOut.Empty() {
		t.Fatalf("DefaultClient applies an opt-out: %+v", DefaultClient.RobotsOptOut)
	}
	wc, err := NewWorkerClient()
	if err != nil || !wc.RobotsOptOut.Matches("example.org") {
		t.Fatalf("NewWorkerClient: %+v, %v", wc, err)
	}

	// The keeper's client refuses a disallowed path with the variable set to every host.
	var requested []string
	c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
		requested = append(requested, r.URL.Path)
		if r.URL.Path == "/robots.txt" {
			return textResponse(200, "text/plain", "User-agent: *\nDisallow: /private/\n"), nil
		}
		return textResponse(200, "text/plain", "body"), nil
	})
	if _, _, _, err := c.Fetch(context.Background(), "https://example.org/private/x", 0); err == nil || !strings.Contains(err.Error(), "disallowed by robots.txt") {
		t.Fatalf("keeper client under TIDED_ROBOTS_OPT_OUT=*: err = %v, requested %v", err, requested)
	}
}

func TestGatePacesDispatchesPerOrigin(t *testing.T) {
	drv, _ := recordingDriver(t)
	t.Setenv("TIDED_DRIVER_GATEDEMO", drv)
	sleeps := freshPacer(t)
	stubPrecheck(t, func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
		v := &RobotsVerdict{Allowed: true, Outcome: RobotsOutcomeExplicitAllow, Status: 200}
		if strings.Contains(req.Source, "slow.example") {
			v.CrawlDelayMS = 3000
		}
		return WorkerResponse{Robots: v}, nil
	})
	run := func(src string, intervalMS int64) {
		t.Helper()
		if _, err := RunWorker(context.Background(), "", WorkerRequest{Source: src, Shape: "page", Driver: "gatedemo", HostIntervalMS: intervalMS}); err != nil {
			t.Fatalf("RunWorker(%s): %v", src, err)
		}
	}
	// Each run is two requests to the origin, the robots.txt precheck and the dispatch, and each
	// waits its interval after the one before it on that origin.
	run("https://example.org/a", 0)    // precheck: first contact, no wait; dispatch: default after the precheck
	run("https://example.org/b", 0)    // precheck: default after dispatch a; dispatch: default after the precheck
	run("https://other.example/a", 0)  // new origin: only the dispatch waits
	run("https://example.org/c", 1500) // module interval: the 1.5 s since dispatch b less the 250 ms already past, then 1.5 s
	run("https://slow.example/a", 0)   // the verdict's Crawl-delay spaces the first dispatch from the precheck
	run("https://slow.example/b", 0)   // and both requests of the next run
	want := []time.Duration{
		DefaultMinInterval,
		DefaultMinInterval, DefaultMinInterval,
		DefaultMinInterval,
		1250 * time.Millisecond, 1500 * time.Millisecond,
		3 * time.Second,
		3 * time.Second, 3 * time.Second,
	}
	if len(*sleeps) != len(want) {
		t.Fatalf("sleeps = %v, want %v", *sleeps, want)
	}
	for i, d := range want {
		if (*sleeps)[i] != d {
			t.Fatalf("sleeps = %v, want %v", *sleeps, want)
		}
	}
}

// echoDriver writes a POSIX fixture driver that records the source it was given, one per line.
func echoDriver(t *testing.T) (bin, logPath string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture driver")
	}
	dir := t.TempDir()
	logPath = filepath.Join(dir, "sources.log")
	bin = filepath.Join(dir, "echo-driver.sh")
	script := "#!/bin/sh\nset -eu\nsed -n 's/.*\"source\":\"\\([^\"]*\\)\".*/\\1/p' >> '" + logPath + "'\necho >> '" + logPath + "'\n" +
		`printf '{"files":[{"path":"index","content":"b2s=","mime_type":"text/plain"}],"content_type":"text/plain","raw_bytes":2}'` + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, logPath
}

func sourcesGiven(t *testing.T, logPath string) []string {
	t.Helper()
	b, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

// A source the keeper cannot parse as a clean http(s) URL never reaches an external driver: a
// browser or curl would still request it, and the keeper has checked nothing about it.
func TestGateRefusesSourcesTheKeeperCannotParse(t *testing.T) {
	drv, logPath := echoDriver(t)
	t.Setenv("TIDED_DRIVER_GATEDEMO", drv)
	t.Setenv("TIDED_ALLOW_LOOPBACK", "")
	freshPacer(t)
	calls := allowAllPrecheck(t)

	for _, src := range []string{
		"https://example.org/private/x#%zz",
		"https://@example.org/private/x",
		"https://user:pw@example.org/private/x",
		"https://exa%6dple.org/private/x",
		`https://example.org\private\x`,
		"http://@169.254.169.254/latest/meta-data",
		"http://@127.0.0.1:9/private/x",
		"https://example.org/private/x\twith-tab",
		"//example.org/private/x",
		"example.org/private/x",
		"custom://catalog/items",
		"file:///etc/hosts",
		"view-source:https://example.org/private/x",
		"",
	} {
		_, err := RunWorker(context.Background(), "", WorkerRequest{Source: src, Shape: "page", Driver: "gatedemo"})
		if err == nil {
			t.Errorf("%q reached an external driver", src)
			continue
		}
		if class, reason, _, _ := ClassifyError(err); class != OutcomeFailedConfig || reason != ReasonInvalidRequest {
			t.Errorf("%q: class=%q reason=%q err=%v, want failed_config invalid_request", src, class, reason, err)
		}
	}
	if got := sourcesGiven(t, logPath); len(got) != 0 || calls.Load() != 0 {
		t.Fatalf("unparseable sources: driver was given %q, prechecks=%d", got, calls.Load())
	}

	// A blocked host is refused before the precheck and before the driver.
	if _, err := RunWorker(context.Background(), "", WorkerRequest{Source: "http://127.0.0.1:9/x", Shape: "page", Driver: "gatedemo"}); err == nil {
		t.Fatal("loopback source reached an external driver without TIDED_ALLOW_LOOPBACK")
	}
	if got := sourcesGiven(t, logPath); len(got) != 0 || calls.Load() != 0 {
		t.Fatalf("blocked host: driver was given %q, prechecks=%d", got, calls.Load())
	}

	// The driver is given the URL the keeper checked, not the string it was handed.
	if _, err := RunWorker(context.Background(), "", WorkerRequest{Source: "  HTTPS://EXAMPLE.org/Open Page?q=1#frag ", Shape: "page", Driver: "gatedemo"}); err != nil {
		t.Fatalf("clean source: %v", err)
	}
	if got := sourcesGiven(t, logPath); len(got) != 1 || got[0] != "https://example.org/Open%20Page?q=1#frag" {
		t.Fatalf("driver was given %q, want the normalised URL", got)
	}
}

func TestPacerBoundsInFlightDispatchesPerOrigin(t *testing.T) {
	p := &originPacer{}
	first, err := p.acquire(context.Background(), "https://example.org", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	// The single slot is taken: a second dispatch waits until its context ends.
	short, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := p.acquire(short, "https://example.org", 0, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second dispatch with the slot held: err = %v", err)
	}
	// A caller that allows two in flight is admitted beside the first.
	second, err := p.acquire(context.Background(), "https://example.org", 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	// Another origin has its own slots.
	other, err := p.acquire(context.Background(), "https://other.example", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	other()

	got := make(chan error, 1)
	go func() {
		rel, err := p.acquire(context.Background(), "https://example.org", 0, 1)
		if err == nil {
			rel()
		}
		got <- err
	}()
	second()
	second() // releasing twice frees one slot
	select {
	case err := <-got:
		t.Fatalf("waiter admitted with one dispatch still in flight: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	first()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter was not admitted after the slot was released")
	}
}

func TestPacerDropsIdleOrigins(t *testing.T) {
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	p := &originPacer{now: func() time.Time { return now }}
	held, err := p.acquire(context.Background(), "https://held.example", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		rel, err := p.acquire(context.Background(), "https://idle"+string(rune('a'+i))+".example", 0, 1)
		if err != nil {
			t.Fatal(err)
		}
		rel()
	}
	now = now.Add(pacerIdleAfter + time.Second)
	p.mu.Lock()
	p.sweepLocked(now)
	left := len(p.origins)
	_, heldKept := p.origins["https://held.example"]
	p.mu.Unlock()
	if left != 1 || !heldKept {
		t.Fatalf("after sweep: %d origins kept, held kept = %v; want only the origin with a dispatch in flight", left, heldKept)
	}
	held()
}

func TestCheckExternalSourceHoldsNoSlot(t *testing.T) {
	freshPacer(t)
	calls := allowAllPrecheck(t)
	// Two seeds on one origin: the check takes no pacing slot, so the second is answered too.
	for _, seed := range []string{"https://example.org/a", "https://example.org/b"} {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		check, err := CheckExternalSource(ctx, seed, nil)
		cancel()
		if err != nil || check.Policy != "" || check.Origin != "https://example.org" || check.URL != seed {
			t.Fatalf("CheckExternalSource(%s) = %+v, %v", seed, check, err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("prechecks = %d, want 2", calls.Load())
	}
	keeperPacer.mu.Lock()
	n := len(keeperPacer.origins)
	keeperPacer.mu.Unlock()
	if n != 0 {
		t.Fatalf("check-only call registered %d pacing origin(s)", n)
	}
}

func TestParseWebURLNormalisesThePath(t *testing.T) {
	for in, want := range map[string]string{
		"https://example.org":                         "https://example.org",
		"https://example.org/":                        "https://example.org/",
		"https://example.org/a/b?x=%70#f":             "https://example.org/a/b?x=%70#f",
		"https://example.org/public/../private/x":     "https://example.org/private/x",
		"https://example.org/./private/x":             "https://example.org/private/x",
		"https://example.org/%70rivate/x":             "https://example.org/private/x",
		"https://example.org/public/%2e%2e/private/x": "https://example.org/private/x",
		"https://example.org/public/.%2E/private/x":   "https://example.org/private/x",
		"https://example.org/public/%2e/../private/x": "https://example.org/private/x",
		"https://example.org/../../private/x":         "https://example.org/private/x",
		"https://example.org/a/b/..":                  "https://example.org/a/",
		"https://example.org/a/b/.":                   "https://example.org/a/b/",
		"https://example.org/..":                      "https://example.org/",
		"https://example.org/a//b":                    "https://example.org/a//b",
		"https://example.org/a%2Fb/../c":              "https://example.org/c",
		"https://example.org/.well-known/x":           "https://example.org/.well-known/x",
		"https://example.org/caf%c3%a9":               "https://example.org/caf%C3%A9",
		"https://example.org/a b":                     "https://example.org/a%20b",
		`https://example.org/public\..\private/x`:     "https://example.org/public%5C..%5Cprivate/x",
		"HTTPS://Example.ORG/Path":                    "https://example.org/Path",
		"https://example.org/public/..;/private/x":    "https://example.org/public/..;/private/x",
		"https://example.org/public/...//private/x":   "https://example.org/public/...//private/x",
		"https://example.org/x/..%2Fprivate/y":        "https://example.org/x/..%2Fprivate/y",
	} {
		u, err := parseWebURL(in)
		if err != nil {
			t.Errorf("parseWebURL(%q): %v", in, err)
			continue
		}
		if got := u.String(); got != want {
			t.Errorf("parseWebURL(%q) = %q, want %q", in, got, want)
		}
		again, err := parseWebURL(u.String())
		if err != nil || again.String() != u.String() {
			t.Errorf("parseWebURL is not stable on %q: %v, %v", u.String(), again, err)
		}
	}
}

// One path has one robots.txt verdict however it is spelled, for the built-in fetch and for an
// external driver, and the request that follows carries the spelling that was checked.
func TestRobotsVerdictFollowsThePathAServerWouldRoute(t *testing.T) {
	drv, logPath := echoDriver(t)
	t.Setenv("TIDED_DRIVER_GATEDEMO", drv)
	freshPacer(t)
	var requested []string
	c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/robots.txt" {
			return textResponse(200, "text/plain", "User-agent: *\nDisallow: /private/\n"), nil
		}
		requested = append(requested, r.URL.EscapedPath())
		return textResponse(200, "text/plain", "body"), nil
	})
	clientPrecheck(t, c)

	for _, src := range []string{
		"https://example.org/public/../private/x",
		"https://example.org/./private/x",
		"https://example.org/%70rivate/x",
		"https://example.org/public/%2e%2e/private/x",
		"https://example.org/private/x",
	} {
		if _, _, _, err := c.Fetch(context.Background(), src, 0); err == nil || !strings.Contains(err.Error(), "disallowed by robots.txt") {
			t.Errorf("built-in fetch of %q: err = %v, want a robots.txt refusal", src, err)
		}
		_, err := RunWorker(context.Background(), "", WorkerRequest{Source: src, Shape: "page", Driver: "gatedemo"})
		if _, reason, _, _ := ClassifyError(err); err == nil || reason != ReasonRobotsDisallow {
			t.Errorf("external driver for %q: reason=%q err=%v, want robots_disallow", src, reason, err)
		}
	}
	if len(requested) != 0 || len(sourcesGiven(t, logPath)) != 0 {
		t.Fatalf("a disallowed path was requested: built-in %q, driver %q", requested, sourcesGiven(t, logPath))
	}

	if _, _, final, err := c.Fetch(context.Background(), "https://example.org/private/../open/%7Epage", 0); err != nil || final != "https://example.org/open/~page" {
		t.Fatalf("allowed path: final=%q err=%v", final, err)
	}
	if len(requested) != 1 || requested[0] != "/open/~page" {
		t.Fatalf("requested %q, want the checked spelling /open/~page", requested)
	}
	if _, err := RunWorker(context.Background(), "", WorkerRequest{Source: "https://example.org/private/../open/%7Epage", Shape: "page", Driver: "gatedemo"}); err != nil {
		t.Fatalf("external driver for an allowed path: %v", err)
	}
	if got := sourcesGiven(t, logPath); len(got) != 1 || got[0] != "https://example.org/open/~page" {
		t.Fatalf("driver was given %q, want the checked spelling", got)
	}
}

// A dispatch cancelled while it waits for its turn never started, so the origin's clock goes
// back to where it was: the next dispatch waits one interval from the last real start, not two.
func TestCancelledWaitGivesItsTurnBack(t *testing.T) {
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	cancelNext := false
	var waits []time.Duration
	p := &originPacer{
		now: func() time.Time { return now },
		sleep: func(_ context.Context, d time.Duration) error {
			waits = append(waits, d)
			if cancelNext {
				return context.Canceled
			}
			now = now.Add(d)
			return nil
		},
	}
	const origin = "https://example.org"
	first, err := p.acquire(context.Background(), origin, time.Hour, 1)
	if err != nil {
		t.Fatal(err)
	}
	first()

	cancelNext = true
	if _, err := p.acquire(context.Background(), origin, time.Hour, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait: err = %v", err)
	}
	cancelNext = false
	third, err := p.acquire(context.Background(), origin, time.Hour, 1)
	if err != nil {
		t.Fatal(err)
	}
	third()
	if len(waits) != 2 || waits[0] != time.Hour || waits[1] != time.Hour {
		t.Fatalf("waits = %v, want one hour each: the cancelled turn was given back", waits)
	}
	p.mu.Lock()
	inUse := p.origins[origin].inUse
	p.mu.Unlock()
	if inUse != 0 {
		t.Fatalf("slots still held after a cancelled wait: %d", inUse)
	}
}

// An origin asked for an interval longer than the idle limit keeps its clock until that interval
// has run, and idle origins are dropped on a timer, not on a count of dispatches.
func TestPacerKeepsAnOriginForItsLongestInterval(t *testing.T) {
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	var waits []time.Duration
	p := &originPacer{
		now: func() time.Time { return now },
		sleep: func(_ context.Context, d time.Duration) error {
			waits = append(waits, d)
			now = now.Add(d)
			return nil
		},
	}
	take := func(origin string, interval time.Duration) {
		t.Helper()
		rel, err := p.acquire(context.Background(), origin, interval, 1)
		if err != nil {
			t.Fatal(err)
		}
		rel()
	}
	const slow, quick = "https://slow.example", "https://quick.example"
	take(slow, 30*time.Minute)
	take(quick, 0)

	// Eleven minutes on, a dispatch elsewhere triggers the timed scan: the quick origin is past
	// the idle limit and goes, the slow one still has nineteen minutes of its interval to run.
	now = now.Add(11 * time.Minute)
	take("https://third.example", 0)
	p.mu.Lock()
	_, slowKept := p.origins[slow]
	_, quickKept := p.origins[quick]
	p.mu.Unlock()
	if !slowKept || quickKept {
		t.Fatalf("after 11 minutes: slow kept=%v quick kept=%v, want true and false", slowKept, quickKept)
	}
	take(slow, 30*time.Minute)
	if len(waits) != 1 || waits[0] != 19*time.Minute {
		t.Fatalf("waits = %v, want the nineteen minutes left of the interval", waits)
	}

	// Once the interval has run and the origin has sat idle past it, it is dropped.
	now = now.Add(31 * time.Minute)
	take("https://fourth.example", 0)
	p.mu.Lock()
	_, slowKept = p.origins[slow]
	p.mu.Unlock()
	if slowKept {
		t.Fatal("an origin idle past its longest interval was kept")
	}
}

// The robots.txt precheck is a request to the origin, so the first dispatch waits its interval
// after it, and a failed precheck leaves a known Crawl-delay in place.
func TestFirstDispatchIsSpacedFromThePrecheck(t *testing.T) {
	drv, logPath := recordingDriver(t)
	t.Setenv("TIDED_DRIVER_GATEDEMO", drv)
	sleeps := freshPacer(t)
	fail := false
	stubPrecheck(t, func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
		if fail {
			// What the keeper's own child answers when robots.txt could not be read: the error
			// beside a verdict that holds no Crawl-delay.
			return WorkerResponse{Robots: &RobotsVerdict{Outcome: RobotsOutcomeHTTPError, Status: 503}}, errors.New("robots check: https://example.org/robots.txt returned status 503")
		}
		return WorkerResponse{Robots: &RobotsVerdict{Allowed: true, Outcome: RobotsOutcomeExplicitAllow, Status: 200, CrawlDelayMS: 2000}}, nil
	})
	run := func() error {
		_, err := RunWorker(context.Background(), "", WorkerRequest{Source: "https://example.org/a", Shape: "page", Driver: "gatedemo"})
		return err
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if len(*sleeps) != 1 || (*sleeps)[0] != 2*time.Second {
		t.Fatalf("first dispatch: sleeps = %v, want the Crawl-delay between the precheck and the dispatch", *sleeps)
	}

	// A precheck that fails still waited its turn, started no driver, and did not forget the delay.
	fail = true
	if err := run(); err == nil || !strings.Contains(err.Error(), "robots check") {
		t.Fatalf("failed precheck: err = %v", err)
	}
	fail = false
	if err := run(); err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{2 * time.Second, 2 * time.Second, 2 * time.Second, 2 * time.Second}
	if len(*sleeps) != len(want) {
		t.Fatalf("sleeps = %v, want %v", *sleeps, want)
	}
	for i, d := range want {
		if (*sleeps)[i] != d {
			t.Fatalf("sleeps = %v, want %v", *sleeps, want)
		}
	}
	if n := driverStarts(t, logPath); n != 2 {
		t.Fatalf("driver starts = %d, want 2", n)
	}

	// An opted-out host has no precheck, so only successive dispatches are spaced.
	t.Setenv(RobotsOptOutEnv, "optout.example")
	before := len(*sleeps)
	for i := 0; i < 2; i++ {
		if _, err := RunWorker(context.Background(), "", WorkerRequest{Source: "https://optout.example/a", Shape: "page", Driver: "gatedemo"}); err != nil {
			t.Fatal(err)
		}
	}
	if got := (*sleeps)[before:]; len(got) != 1 || got[0] != DefaultMinInterval {
		t.Fatalf("opted-out host: sleeps = %v, want one default interval between the two dispatches", got)
	}
}

// A driver started once for several sources (a discovery driver and its seeds) has every source
// checked, every robots.txt request paced on its origin, and one slot held per origin.
func TestGateExternalSourcesChecksAndPacesEverySource(t *testing.T) {
	sleeps := freshPacer(t)
	var asked []string
	stubPrecheck(t, func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
		asked = append(asked, req.Source)
		allowed := !strings.Contains(req.Source, "/private/")
		outcome := RobotsOutcomeExplicitAllow
		if !allowed {
			outcome = RobotsOutcomeExplicitDisallow
		}
		return WorkerResponse{Robots: &RobotsVerdict{Allowed: allowed, Outcome: outcome, Status: 200}}, nil
	})
	t.Setenv(RobotsOptOutEnv, "optout.example")

	seeds := []string{
		"https://b.example/one",
		"https://a.example/x/../one",
		"https://a.example/two",
		"https://optout.example/private/three",
	}
	release, checks, err := GateExternalSources(context.Background(), seeds, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	wantURLs := []string{"https://b.example/one", "https://a.example/one", "https://a.example/two", "https://optout.example/private/three"}
	for i, want := range wantURLs {
		if checks[i].URL != want {
			t.Fatalf("checks[%d].URL = %q, want %q (the order of the seeds, normalised)", i, checks[i].URL, want)
		}
	}
	if checks[3].Policy != RobotsPolicyOptOut || checks[0].Policy != "" {
		t.Fatalf("policies: %+v", checks)
	}
	if len(asked) != 3 {
		t.Fatalf("prechecks asked for %q, want the three sources outside the opt-out", asked)
	}
	// Each origin's robots.txt is read once, whatever the number of its sources. The dispatch to
	// a.example waits its interval after that precheck; b.example's interval has run by then, and
	// the opted-out origin had no request before the dispatch.
	want := []time.Duration{DefaultMinInterval}
	if len(*sleeps) != len(want) || (*sleeps)[0] != want[0] {
		t.Fatalf("sleeps = %v, want %v", *sleeps, want)
	}
	inUse := func() map[string]int {
		keeperPacer.mu.Lock()
		defer keeperPacer.mu.Unlock()
		out := map[string]int{}
		for origin, st := range keeperPacer.origins {
			out[origin] = st.inUse
		}
		return out
	}
	held := inUse()
	if held["https://a.example"] != 1 || held["https://b.example"] != 1 || held["https://optout.example"] != 1 {
		t.Fatalf("slots held while the driver runs: %v, want one per origin", held)
	}
	release()
	release() // releasing twice frees each slot once
	for origin, n := range inUse() {
		if n != 0 {
			t.Fatalf("%s still holds %d slot(s) after release", origin, n)
		}
	}

	// One refused source refuses the run, and nothing stays held.
	if _, _, err := GateExternalSources(context.Background(), []string{"https://a.example/ok", "https://b.example/private/x", "https://c.example/ok"}, 0, 0); err == nil ||
		!strings.Contains(err.Error(), "https://b.example/private/x: disallowed by robots.txt") {
		t.Fatalf("a disallowed seed: err = %v", err)
	}
	if _, _, err := GateExternalSources(context.Background(), []string{"https://a.example/ok", "https://user@b.example/x"}, 0, 0); err == nil {
		t.Fatal("an unparseable seed was accepted")
	}
	for origin, n := range inUse() {
		if n != 0 {
			t.Fatalf("%s holds %d slot(s) after a refused run", origin, n)
		}
	}
}

// Two runs that share origins take their slots in one fixed order, so they finish whatever order
// their seeds are written in.
func TestGateExternalSourcesTakesOriginsInOneOrder(t *testing.T) {
	prev := keeperPacer
	keeperPacer = &originPacer{}
	t.Cleanup(func() { keeperPacer = prev })
	allowAllPrecheck(t)

	done := make(chan error, 2)
	run := func(seeds []string) {
		for i := 0; i < 20; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			release, _, err := GateExternalSources(ctx, seeds, 1, 1)
			cancel()
			if err != nil {
				done <- err
				return
			}
			time.Sleep(time.Millisecond)
			release()
		}
		done <- nil
	}
	go run([]string{"https://a.example/1", "https://b.example/1"})
	go run([]string{"https://b.example/2", "https://a.example/2"})
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("a run did not get its slots: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("two runs sharing origins waited on each other")
		}
	}
}

// One driver start reads each origin's robots.txt once: a single precheck carries every source of
// that origin, and anything short of one verdict per source refuses the run.
func TestGateReadsRobotsOncePerOrigin(t *testing.T) {
	freshPacer(t)
	type asked struct {
		first string
		rest  []string
	}
	var requests []asked
	answer := func(allow func(string) bool, drop int) Precheck {
		return func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
			requests = append(requests, asked{req.Source, req.PrecheckSources})
			var resp WorkerResponse
			for _, src := range append([]string{req.Source}, req.PrecheckSources...) {
				v := RobotsVerdict{Allowed: allow(src), Outcome: RobotsOutcomeExplicitAllow, Status: 200, CrawlDelayMS: 2000}
				resp.RobotsAll = append(resp.RobotsAll, v)
			}
			resp.Robots = &resp.RobotsAll[0]
			resp.RobotsAll = resp.RobotsAll[:len(resp.RobotsAll)-drop]
			return resp, nil
		}
	}
	all := func(string) bool { return true }
	seeds := []string{"https://b.example/1", "https://a.example/1", "https://a.example/x/../2", "https://b.example/2", "https://a.example/3"}

	release, checks, err := gateExternalSources(context.Background(), seeds, 0, 0, answer(all, 0))
	if err != nil {
		t.Fatal(err)
	}
	release()
	if len(requests) != 2 ||
		requests[0].first != "https://b.example/1" || len(requests[0].rest) != 1 || requests[0].rest[0] != "https://b.example/2" ||
		requests[1].first != "https://a.example/1" || len(requests[1].rest) != 2 || requests[1].rest[0] != "https://a.example/2" || requests[1].rest[1] != "https://a.example/3" {
		t.Fatalf("prechecks = %+v, want one per origin carrying all its sources", requests)
	}
	for i, want := range []string{"https://b.example/1", "https://a.example/1", "https://a.example/2", "https://b.example/2", "https://a.example/3"} {
		if checks[i].URL != want || checks[i].CrawlDelay != 2*time.Second {
			t.Fatalf("checks[%d] = %+v, want %s with the origin's Crawl-delay", i, checks[i], want)
		}
	}

	// A disallowed source anywhere in the batch refuses the run and names that source.
	_, _, err = gateExternalSources(context.Background(), seeds, 0, 0, answer(func(src string) bool { return src != "https://a.example/3" }, 0))
	if _, reason, _, _ := ClassifyError(err); err == nil || reason != ReasonRobotsDisallow || !strings.Contains(err.Error(), "https://a.example/3: disallowed by robots.txt") {
		t.Fatalf("disallowed source in a batch: reason=%q err=%v", reason, err)
	}
	// Fewer verdicts than sources is no answer.
	_, _, err = gateExternalSources(context.Background(), seeds, 0, 0, answer(all, 1))
	if err == nil || !strings.Contains(err.Error(), "robots check: precheck returned 1 verdicts for 2 sources") {
		t.Fatalf("short answer: err = %v", err)
	}
	// One unparseable source refuses the run before any precheck is made.
	requests = nil
	_, _, err = gateExternalSources(context.Background(), append(seeds[:2:2], "https://user@c.example/x"), 0, 0, answer(all, 0))
	if _, reason, _, _ := ClassifyError(err); err == nil || reason != ReasonInvalidRequest || len(requests) != 0 {
		t.Fatalf("unparseable source: reason=%q err=%v prechecks=%d", reason, err, len(requests))
	}
	keeperPacer.mu.Lock()
	defer keeperPacer.mu.Unlock()
	for origin, st := range keeperPacer.origins {
		if st.inUse != 0 {
			t.Fatalf("%s holds %d slot(s) after refused runs", origin, st.inUse)
		}
	}
}
