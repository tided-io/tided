// Package fetch pulls one source over HTTP and turns it into stored text by shape.
// Enforces robots.txt, per-host politeness, redirect checks, and bytes_per_fetch ceilings.
package fetch

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"

	"github.com/tided-io/tided/internal/charset"
	"github.com/tided-io/tided/internal/netguard"
	"github.com/tided-io/tided/internal/pagecomp"
	"github.com/tided-io/tided/internal/robots"
	"github.com/tided-io/tided/internal/webdate"
	"github.com/tided-io/tided/internal/weburl"
)

const UserAgent = "TIDED/0.1 (+https://tided.io/bot)"

// MaxBytes is the default bytes-per-fetch ceiling when a project budget does not set one.
const MaxBytes = 8 << 20

const (
	// DefaultMinInterval is the minimum gap between HTTP requests to the same origin.
	DefaultMinInterval = 250 * time.Millisecond
	// DefaultMaxConcurrent is the default per-origin in-flight request limit.
	DefaultMaxConcurrent = 1
	// DefaultMaxCrawlDelay is the largest robots.txt Crawl-delay accepted before failing closed.
	DefaultMaxCrawlDelay = 60 * time.Second
	// DefaultRobotsTTL bounds how long a fetched robots.txt is cached per origin.
	DefaultRobotsTTL = 15 * time.Minute

	maxRobotsBytes = 512 << 10
	maxRedirects   = 5
)

var (
	reSpaces = regexp.MustCompile(`[ \t\r\f\v]+`)
	reLines  = regexp.MustCompile(`\n{3,}`)
)

// RobotsOutcome constants classify what /robots.txt actually returned so downstream discovery
// and formula policy gates can distinguish explicit Disallow from WAF challenges or HTTP errors.
const (
	RobotsOutcomeExplicitAllow    = "explicit_allow"
	RobotsOutcomeExplicitDisallow = "explicit_disallow"
	RobotsOutcomeAbsent           = "absent"
	RobotsOutcomeHTMLNonRobots    = "html_non_robots"
	RobotsOutcomeHTTPError        = "http_error"
	RobotsOutcomeNetworkError     = "network_error"
)

type robotsEntry struct {
	rules         string
	compiled      *robots.Compiled
	status        int
	contentType   string
	htmlNonRobots bool
	fetchedAt     time.Time
}

// Client fetches HTTP(S) sources with robots.txt enforcement, per-origin politeness,
// dial-time SSRF protection, redirect validation, and byte-ceiling checks.
type Client struct {
	HTTPClient     *http.Client
	NetPolicy      *netguard.Policy
	RedirectFilter func(*url.URL) error
	MinInterval    time.Duration
	MaxConcurrent  int
	MaxCrawlDelay  time.Duration
	RobotsTTL      time.Duration
	RobotsOptOut   RobotsOptOut // operator host list from TIDED_ROBOTS_OPT_OUT (DR-011)
	Now            func() time.Time
	Sleep          func(context.Context, time.Duration) error

	mu           sync.Mutex
	rules        map[string]robotsEntry
	robotsFlight map[string]chan struct{}
	last         map[string]time.Time
	delays       map[string]time.Duration
	sems         map[string]chan struct{}
}

// NewClient constructs a polite HTTP fetcher with dial-time SSRF protection, HTTP/2 pooling,
// and default ceilings and intervals. It enforces robots.txt for every host: the operator opt-out
// (DR-011) is applied by NewWorkerClient alone, so a fetch the keeper makes in its own process is
// never one whose robots.txt check was skipped.
func NewClient() *Client {
	return &Client{
		HTTPClient: &http.Client{
			Transport: netguard.NewDefaultSafeTransport(),
			Timeout:   60 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		MinInterval:   DefaultMinInterval,
		MaxConcurrent: DefaultMaxConcurrent,
		MaxCrawlDelay: DefaultMaxCrawlDelay,
		RobotsTTL:     DefaultRobotsTTL,
		rules:         map[string]robotsEntry{},
		last:          map[string]time.Time{},
		delays:        map[string]time.Duration{},
		sems:          map[string]chan struct{}{},
	}
}

// NewWorkerClient is NewClient for an isolated worker process: it applies the operator's
// TIDED_ROBOTS_OPT_OUT list. Only worker entry points call it, because a worker's result is the
// one that carries the robots_policy mark back to the keeper. The one other reader of the list is
// the keeper's gate in front of a binary that is not its own worker (gate.go). An invalid value is
// an error and no client is returned.
func NewWorkerClient() (*Client, error) {
	optOut, err := RobotsOptOutFromEnv()
	if err != nil {
		return nil, failedConfig(ReasonInvalidRequest, err)
	}
	c := NewClient()
	c.RobotsOptOut = optOut
	return c, nil
}

// NewClientWithPolicy constructs a polite HTTP fetcher enforcing an explicit netguard.Policy.
func NewClientWithPolicy(p netguard.Policy) *Client {
	cp := p
	c := NewClient()
	c.NetPolicy = &cp
	c.HTTPClient = &http.Client{
		Transport: netguard.NewSafeTransport(cp),
		Timeout:   60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return c
}

func (c *Client) netPolicy() netguard.Policy {
	if c.NetPolicy != nil {
		return *c.NetPolicy
	}
	return netguard.DefaultPolicy()
}

// DefaultClient is the package-level polite HTTP client used by Get and GetWithLimit.
var DefaultClient = NewClient()

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{
		Transport: netguard.NewSafeTransport(c.netPolicy()),
		Timeout:   60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (c *Client) minInterval() time.Duration {
	if c.MinInterval > 0 {
		return c.MinInterval
	}
	return DefaultMinInterval
}

func (c *Client) maxCrawlDelay() time.Duration {
	if c.MaxCrawlDelay > 0 {
		return c.MaxCrawlDelay
	}
	return DefaultMaxCrawlDelay
}

func (c *Client) robotsTTL() time.Duration {
	if c.RobotsTTL > 0 {
		return c.RobotsTTL
	}
	return DefaultRobotsTTL
}

func (c *Client) maxConcurrent() int {
	if c.MaxConcurrent > 0 {
		return c.MaxConcurrent
	}
	return DefaultMaxConcurrent
}

func (c *Client) initMapsLocked() {
	if c.rules == nil {
		c.rules = map[string]robotsEntry{}
	}
	if c.robotsFlight == nil {
		c.robotsFlight = map[string]chan struct{}{}
	}
	if c.last == nil {
		c.last = map[string]time.Time{}
	}
	if c.delays == nil {
		c.delays = map[string]time.Duration{}
	}
	if c.sems == nil {
		c.sems = map[string]chan struct{}{}
	}
}

type (
	ctxMinIntervalKey   struct{}
	ctxMaxConcurrentKey struct{}
)

// withMinInterval attaches a per-request minimum host interval without mutating a shared Client.
func withMinInterval(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, ctxMinIntervalKey{}, d)
}

// withMaxConcurrent attaches a per-request per-origin concurrency ceiling without mutating a shared Client.
func withMaxConcurrent(ctx context.Context, n int) context.Context {
	return context.WithValue(ctx, ctxMaxConcurrentKey{}, n)
}

func (c *Client) acquireOrigin(ctx context.Context, origin string) (func(), error) {
	limit := c.maxConcurrent()
	if v, ok := ctx.Value(ctxMaxConcurrentKey{}).(int); ok && v > 0 {
		limit = v
	}
	c.mu.Lock()
	c.initMapsLocked()
	sem, ok := c.sems[origin]
	if !ok {
		sem = make(chan struct{}, limit)
		c.sems[origin] = sem
	}
	c.mu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// parseWebURL reads raw as a web address the keeper fetches (see weburl.Parse) and types the
// refusal as a configuration failure.
func parseWebURL(raw string) (*url.URL, error) {
	u, err := weburl.Parse(raw)
	if err != nil {
		return nil, failedConfig(ReasonInvalidRequest, err)
	}
	return u, nil
}

func originOf(u *url.URL) string {
	return u.Scheme + "://" + u.Host
}

func (c *Client) waitForOrigin(ctx context.Context, origin string) error {
	c.mu.Lock()
	c.initMapsLocked()
	now := c.now()
	gap := c.minInterval()
	if v, ok := ctx.Value(ctxMinIntervalKey{}).(time.Duration); ok && v >= 0 {
		gap = v
	}
	if d := c.delays[origin]; d > gap {
		gap = d
	}
	var wait time.Duration
	if last, ok := c.last[origin]; ok {
		next := last.Add(gap)
		if next.After(now) {
			wait = next.Sub(now)
			c.last[origin] = next
		} else {
			c.last[origin] = now
		}
	} else {
		c.last[origin] = now
	}
	c.mu.Unlock()

	if wait > 0 {
		if err := c.sleep(ctx, wait); err != nil {
			return err
		}
	}
	return nil
}

// FetchResult holds the payload, metadata, HTTP conditional-GET validators, and optional redirect trace.
type FetchResult struct {
	Body          []byte // as the response held it; Text is the same document in UTF-8
	ContentType   string
	FinalURL      string
	StatusCode    int
	ETag          string
	LastModified  string
	NotModified   bool
	RedirectTrace *RedirectTrace

	contentType string    // the Content-Type with its parameters, as the response sent it
	modified    string    // the Last-Modified of the response, also of one a redirect led to
	answered    time.Time // when the server says it answered, else when the answer came
}

// Text returns the body of a text document in UTF-8, and the name of the encoding it was read in,
// "" when that is the body byte for byte. A body that is no text is returned as it came.
func (r FetchResult) Text() (text []byte, from string) {
	return charset.ToUTF8(r.Body, cmp.Or(r.contentType, r.ContentType))
}

// sourceDate returns the date the source gives the document and the basis of that date (DR-007). It
// is the zero time when the source gives none, or only the time of its answer. text is the document
// in UTF-8, nil after a 304. A feed is dated by what it says: the file of one is often written anew
// with no new entry in it.
func (r FetchResult) sourceDate(shape string, text []byte) (asOf time.Time, basis string) {
	if shape == "feed" {
		return feedDate(text, r.answered)
	}
	if t, err := http.ParseTime(r.modified); err == nil && webdate.Plausible(t, r.answered) {
		return t.UTC(), webdate.LastModified
	}
	return time.Time{}, ""
}

// answeredAt returns the time the server gives its answer, and now when it gives none.
func answeredAt(h http.Header, now time.Time) time.Time {
	if t, err := http.ParseTime(h.Get("Date")); err == nil {
		return t
	}
	return now
}

func (c *Client) doOnce(ctx context.Context, u *url.URL, maxBytes int, etag, lastModified string, extraHeaders map[string]string) ([]byte, int, http.Header, error) {
	if err := checkRedirectHosts(ctx, u.Hostname(), u.String()); err != nil {
		return nil, 0, nil, err
	}
	origin := originOf(u)
	release, err := c.acquireOrigin(ctx, origin)
	if err != nil {
		return nil, 0, nil, err
	}
	defer release()
	if err := c.waitForOrigin(ctx, origin); err != nil {
		return nil, 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, 0, nil, err
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "*/*")
	for k, v := range extraHeaders {
		req.Header.Set(http.CanonicalHeaderKey(k), v)
	}
	if v := strings.TrimSpace(etag); v != "" {
		req.Header.Set("If-None-Match", v)
	}
	if v := strings.TrimSpace(lastModified); v != "" {
		req.Header.Set("If-Modified-Since", v)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, 0, nil, err
	}
	defer resp.Body.Close()

	// Do not enforce body size on redirects or 304 Not Modified; Location/validators are handled by the caller.
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, resp.StatusCode, resp.Header, nil
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
	if err != nil {
		return nil, resp.StatusCode, resp.Header, err
	}
	if len(body) > maxBytes {
		return nil, resp.StatusCode, resp.Header, failedConfig(ReasonTooLarge, fmt.Errorf("%s: body exceeds bytes_per_fetch limit (%d bytes)", u.String(), maxBytes))
	}
	return body, resp.StatusCode, resp.Header, nil
}

// RobotsReport summarizes the evaluated robots.txt policy and declared Sitemap URLs for one target.
type RobotsReport struct {
	Origin      string
	Allowed     bool
	StatusCode  int
	ContentType string
	Outcome     string
	CrawlDelay  time.Duration
	Sitemaps    []string
	Policy      string // RobotsPolicyOptOut when the operator opted this host out (DR-011)
}

func normalizeCT(ct string) string {
	return strings.ToLower(strings.TrimSpace(strings.SplitN(ct, ";", 2)[0]))
}

// isHTMLRobotsBody reports whether what a site returned for /robots.txt is an HTML page and not a
// robots.txt file: a catch-all page or an error page served with status 200. It is decided by the
// body. A server that labels a real robots.txt text/html is still read for its rules, as the
// large crawlers do; the Content-Type alone never turns a file with rules into one with none.
func isHTMLRobotsBody(ct string, body []byte) bool {
	trimmed := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(string(body), "\ufeff")))
	if strings.HasPrefix(trimmed, "<!doctype html") || strings.HasPrefix(trimmed, "<html") || strings.HasPrefix(trimmed, "<head") || strings.HasPrefix(trimmed, "<body") {
		return true
	}
	// An HTML label on a body that opens with any other tag is a page, too.
	return strings.Contains(strings.ToLower(ct), "html") && strings.HasPrefix(trimmed, "<")
}

func (c *Client) ensureRobotsEntry(ctx context.Context, origin string) (robotsEntry, error) {
	for {
		c.mu.Lock()
		c.initMapsLocked()
		entry, ok := c.rules[origin]
		if ok && c.now().Sub(entry.fetchedAt) < c.robotsTTL() {
			c.mu.Unlock()
			return entry, nil
		}
		if waitCh, inFlight := c.robotsFlight[origin]; inFlight {
			c.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return robotsEntry{}, ctx.Err()
			}
		}
		waitCh := make(chan struct{})
		c.robotsFlight[origin] = waitCh
		c.mu.Unlock()

		robotsURL, err := parseWebURL(origin + "/robots.txt")
		var fetchedEntry robotsEntry
		if err != nil {
			err = fmt.Errorf("robots check: %w", err)
		} else {
			fetchedEntry, err = c.fetchRobots(ctx, robotsURL)
		}

		c.mu.Lock()
		c.initMapsLocked()
		if err == nil {
			fetchedEntry.fetchedAt = c.now()
			c.rules[origin] = fetchedEntry
		}
		delete(c.robotsFlight, origin)
		close(waitCh)
		c.mu.Unlock()
		return fetchedEntry, err
	}
}

// RobotsInfo fetches (or reuses cached) robots.txt for rawURL's origin, applies Crawl-delay
// limits fail-closed, and returns allow status, HTTP status/outcome, effective delay, and declared Sitemap URLs.
func (c *Client) RobotsInfo(ctx context.Context, rawURL string) (RobotsReport, error) {
	u, err := parseWebURL(rawURL)
	if err != nil {
		return RobotsReport{Outcome: RobotsOutcomeNetworkError}, err
	}
	origin := originOf(u)
	optedOut := c.RobotsOptOut.Matches(u.Hostname())
	entry, err := c.ensureRobotsEntry(ctx, origin)
	if err != nil {
		outcome := RobotsOutcomeNetworkError
		if entry.status > 0 {
			outcome = RobotsOutcomeHTTPError
		}
		rep := RobotsReport{
			Origin:      origin,
			StatusCode:  entry.status,
			ContentType: entry.contentType,
			Outcome:     outcome,
		}
		if optedOut {
			// The operator opted this host out: report what robots.txt returned, allow the fetch.
			rep.Allowed = true
			rep.Policy = RobotsPolicyOptOut
			markRobotsSkipped(ctx)
			return rep, nil
		}
		// The same typed failure checkRobots returns, so a caller that asks for the report reads
		// an unreadable robots.txt exactly as a fetch would.
		return rep, robotsFailure(entry.status, err)
	}
	var allowed bool
	var delay time.Duration
	if entry.compiled != nil {
		allowed, delay = entry.compiled.Match(u.EscapedPath(), u.RawQuery)
	} else {
		allowed, delay = robots.Policy(entry.rules, u.EscapedPath(), u.RawQuery)
	}
	if optedOut {
		delay = 0
	}
	if delay > c.maxCrawlDelay() {
		return RobotsReport{
			Origin:      origin,
			StatusCode:  entry.status,
			ContentType: entry.contentType,
			Outcome:     RobotsOutcomeExplicitDisallow,
		}, failedConfig(ReasonCrawlDelay, fmt.Errorf("%s: robots crawl-delay (%s) exceeds limit (%s)", u.String(), delay, c.maxCrawlDelay()))
	}
	c.mu.Lock()
	c.initMapsLocked()
	if delay > 0 {
		c.delays[origin] = delay
	} else {
		delete(c.delays, origin)
	}
	c.mu.Unlock()

	outcome := RobotsOutcomeExplicitAllow
	switch {
	case entry.status == http.StatusNotFound || entry.status == http.StatusGone:
		outcome = RobotsOutcomeAbsent
	case entry.htmlNonRobots:
		outcome = RobotsOutcomeHTMLNonRobots
	case !allowed:
		outcome = RobotsOutcomeExplicitDisallow
	}
	var sitemaps []string
	if !entry.htmlNonRobots {
		sitemaps = robots.Sitemaps(entry.rules)
	}
	rep := RobotsReport{
		Origin:      origin,
		Allowed:     allowed,
		StatusCode:  entry.status,
		ContentType: entry.contentType,
		Outcome:     outcome,
		CrawlDelay:  delay,
		Sitemaps:    sitemaps,
	}
	if optedOut {
		// Outcome stays what robots.txt says; Allowed is the effective answer.
		rep.Allowed = true
		rep.Policy = RobotsPolicyOptOut
		markRobotsSkipped(ctx)
	}
	return rep, nil
}

func (c *Client) checkRobots(ctx context.Context, target *url.URL) error {
	origin := originOf(target)
	if c.RobotsOptOut.Matches(target.Hostname()) {
		markRobotsSkipped(ctx)
		c.mu.Lock()
		c.initMapsLocked()
		delete(c.delays, origin)
		c.mu.Unlock()
		return nil
	}
	entry, err := c.ensureRobotsEntry(ctx, origin)
	if err != nil {
		return robotsFailure(entry.status, err)
	}

	var allowed bool
	var delay time.Duration
	if entry.compiled != nil {
		allowed, delay = entry.compiled.Match(target.EscapedPath(), target.RawQuery)
	} else {
		allowed, delay = robots.Policy(entry.rules, target.EscapedPath(), target.RawQuery)
	}
	if !allowed {
		return failed(OutcomeFailedPermanent, ReasonRobotsDisallow, 0, fmt.Errorf("%s: disallowed by robots.txt", target.String()))
	}
	if delay > c.maxCrawlDelay() {
		return failedConfig(ReasonCrawlDelay, fmt.Errorf("%s: robots crawl-delay (%s) exceeds limit (%s)", target.String(), delay, c.maxCrawlDelay()))
	}
	noteCrawlDelay(ctx, delay)
	c.mu.Lock()
	c.initMapsLocked()
	if delay > 0 {
		c.delays[origin] = delay
	} else {
		delete(c.delays, origin)
	}
	c.mu.Unlock()
	return nil
}

func (c *Client) fetchRobots(ctx context.Context, start *url.URL) (robotsEntry, error) {
	u := start
	seen := map[string]bool{}
	for hop := 0; hop <= 3; hop++ {
		if err := netguard.ValidateHost(u.Hostname(), c.netPolicy()); err != nil {
			return robotsEntry{}, fmt.Errorf("robots check: %w", err)
		}
		if seen[u.String()] {
			return robotsEntry{}, fmt.Errorf("robots check: redirect loop at %s", u.String())
		}
		seen[u.String()] = true
		body, status, hdr, err := c.doOnce(ctx, u, maxRobotsBytes, "", "", nil)
		if err != nil {
			return robotsEntry{status: status}, fmt.Errorf("robots check: %w", err)
		}
		ct := ""
		if hdr != nil {
			ct = normalizeCT(hdr.Get("Content-Type"))
		}
		if status >= 300 && status < 400 {
			loc := strings.TrimSpace(hdr.Get("Location"))
			if loc == "" {
				return robotsEntry{status: status, contentType: ct}, fmt.Errorf("robots check: redirect missing Location header")
			}
			next, err := u.Parse(loc)
			if err != nil {
				return robotsEntry{status: status, contentType: ct}, fmt.Errorf("robots check: invalid redirect: %w", err)
			}
			next, err = parseWebURL(next.String())
			if err != nil {
				return robotsEntry{status: status, contentType: ct}, fmt.Errorf("robots check: %w", err)
			}
			if u.Scheme == "https" && next.Scheme != "https" {
				return robotsEntry{status: status, contentType: ct}, fmt.Errorf("robots check: refused https-to-http redirect")
			}
			u = next
			continue
		}
		switch {
		case status == http.StatusNotFound || status == http.StatusGone:
			return robotsEntry{rules: "", compiled: robots.Compile(""), status: status, contentType: ct}, nil
		case status >= 200 && status < 300:
			isHTML := isHTMLRobotsBody(ct, body)
			rules := string(body)
			if isHTML {
				// Do not parse HTML challenge/SPA fallback pages as robots.txt directives.
				rules = ""
			}
			return robotsEntry{rules: rules, compiled: robots.Compile(rules), status: status, contentType: ct, htmlNonRobots: isHTML}, nil
		default:
			return robotsEntry{status: status, contentType: ct}, fmt.Errorf("robots check: %s returned status %d", u.String(), status)
		}
	}
	return robotsEntry{}, errors.New("robots check: redirect limit reached")
}

// FetchConditional retrieves rawURL while enforcing robots.txt, per-origin politeness,
// redirect validation, and maxBytes (defaulting to MaxBytes when maxBytes <= 0).
// When etag or lastModified is non-empty, conditional headers (If-None-Match, If-Modified-Since)
// are attached strictly on the initial request (hop == 0), never on redirected hops or robots.txt
// fetches. Response validators (ETag, Last-Modified) are likewise captured only when the final
// response arrives on hop == 0 so redirects never leak or replay destination validators.
// An HTTP 304 Not Modified response returns FetchResult{NotModified: true} with any updated validators.
func (c *Client) FetchConditional(ctx context.Context, rawURL string, maxBytes int, etag, lastModified string) (FetchResult, error) {
	return c.FetchConditionalWithOptions(ctx, rawURL, maxBytes, etag, lastModified, false)
}

// FetchConditionalWithOptions extends FetchConditional with opt-in hop-by-hop redirect tracing.
func (c *Client) FetchConditionalWithOptions(ctx context.Context, rawURL string, maxBytes int, etag, lastModified string, recordTrace bool) (FetchResult, error) {
	return c.fetchInternal(ctx, rawURL, maxBytes, etag, lastModified, recordTrace, false)
}

// Probe performs an unconditional polite fetch with full robots.txt, politeness, redirect safety,
// and maxBytes enforcement, returning non-2xx HTTP responses (such as 404 or 410) in FetchResult
// with err == nil so discovery and relocation workflows can inspect status codes and redirect chains.
func (c *Client) Probe(ctx context.Context, rawURL string, maxBytes int, recordTrace bool) (FetchResult, error) {
	return c.fetchInternal(ctx, rawURL, maxBytes, "", "", recordTrace, true)
}

// redirectTarget resolves the address a response at from points to and applies the rules every
// redirect target has to pass before it is requested: a web address, no step down from https to
// http, a host the network policy allows, and the caller's redirect filter. status is the status
// of the response that named the target.
func (c *Client) redirectTarget(from *url.URL, target string, status int) (*url.URL, error) {
	next, err := from.Parse(target)
	if err != nil {
		return nil, failed(OutcomeFailedPermanent, ReasonRedirectRefused, status, fmt.Errorf("%s: invalid redirect: %w", from.String(), err))
	}
	next, err = parseWebURL(next.String())
	if err != nil {
		return nil, err
	}
	if from.Scheme == "https" && next.Scheme != "https" {
		return nil, failed(OutcomeFailedPermanent, ReasonRedirectRefused, status, fmt.Errorf("%s: refused https-to-http redirect", from.String()))
	}
	if err := netguard.ValidateHost(next.Hostname(), c.netPolicy()); err != nil {
		return nil, failed(OutcomeFailedPermanent, ReasonRedirectRefused, status, fmt.Errorf("%s: redirect blocked: %w", next.String(), err))
	}
	if c.RedirectFilter != nil {
		if err := c.RedirectFilter(next); err != nil {
			return nil, err
		}
	}
	return next, nil
}

func (c *Client) fetchInternal(ctx context.Context, rawURL string, maxBytes int, etag, lastModified string, recordTrace, allowNon2xx bool) (FetchResult, error) {
	if maxBytes <= 0 {
		maxBytes = MaxBytes
	}
	u, err := parseWebURL(rawURL)
	if err != nil {
		return FetchResult{}, err
	}
	initialURL := u.String()
	initialOrigin := originOf(u)
	authHeaders := requestHeadersFromCtx(ctx)
	if len(authHeaders) > 0 {
		if err := validateResolvedHeaders(authHeaders); err != nil {
			return FetchResult{}, err
		}
		if err := allowAuthTransport(u, c.netPolicy().AllowLoopback); err != nil {
			return FetchResult{}, err
		}
	}
	var trace *RedirectTrace
	if recordTrace {
		trace = &RedirectTrace{
			Schema:               RedirectTraceSchema,
			InitialURL:           initialURL,
			Hops:                 []RedirectHop{},
			MetaRefreshTargets:   []MetaRefresh{},
			JSRedirectIndicators: []string{},
		}
	}
	// A traced fetch records a refresh declaration as a fact about the page and stays on it.
	followRefresh := trace == nil && followsInstantRefresh(ctx)
	seen := map[string]bool{}
	sawCrossOrigin := false
	for hop := 0; hop <= maxRedirects; hop++ {
		if err := netguard.ValidateHost(u.Hostname(), c.netPolicy()); err != nil {
			return FetchResult{}, fmt.Errorf("%s: %w", u.String(), err)
		}
		if seen[u.String()] {
			return FetchResult{}, failed(OutcomeFailedPermanent, ReasonRedirectRefused, 0, fmt.Errorf("%s: redirect loop", u.String()))
		}
		seen[u.String()] = true
		if originOf(u) != initialOrigin {
			sawCrossOrigin = true
		}

		if err := c.checkRobots(ctx, u); err != nil {
			return FetchResult{}, err
		}
		reqETag, reqLM := "", ""
		if hop == 0 {
			reqETag, reqLM = etag, lastModified
		}
		var hopHeaders map[string]string
		if len(authHeaders) > 0 && !sawCrossOrigin && originOf(u) == initialOrigin {
			hopHeaders = authHeaders
		}
		body, status, hdr, err := c.doOnce(ctx, u, maxBytes, reqETag, reqLM, hopHeaders)
		if err != nil {
			return FetchResult{}, err
		}
		if status == http.StatusNotModified {
			if strings.TrimSpace(reqETag) == "" && strings.TrimSpace(reqLM) == "" {
				return FetchResult{}, fmt.Errorf("%s: status 304 without conditional validator", u.String())
			}
			if trace != nil {
				trace.Hops = append(trace.Hops, RedirectHop{
					Hop:            hop + 1,
					URL:            u.String(),
					Status:         status,
					Mechanism:      "not_modified",
					SetCookieNames: extractCookieNames(hdr),
				})
				trace.FinalURL = u.String()
				trace.HopCount = len(trace.Hops)
				trace.Complete = true
			}
			return FetchResult{
				FinalURL:      u.String(),
				StatusCode:    status,
				ETag:          strings.TrimSpace(hdr.Get("ETag")),
				LastModified:  strings.TrimSpace(hdr.Get("Last-Modified")),
				NotModified:   true,
				RedirectTrace: trace,
				modified:      cmp.Or(hdr.Get("Last-Modified"), reqLM),
				answered:      answeredAt(hdr, c.now()),
			}, nil
		}
		if status >= 300 && status < 400 {
			loc := strings.TrimSpace(hdr.Get("Location"))
			if loc == "" {
				return FetchResult{}, failed(OutcomeFailedPermanent, ReasonRedirectRefused, status, fmt.Errorf("%s: redirect missing Location header", u.String()))
			}
			next, err := c.redirectTarget(u, loc, status)
			if err != nil {
				return FetchResult{}, err
			}
			if trace != nil {
				trace.Hops = append(trace.Hops, RedirectHop{
					Hop:              hop + 1,
					URL:              u.String(),
					Status:           status,
					Mechanism:        "http_redirect",
					LocationRaw:      loc,
					LocationResolved: next.String(),
					SetCookieNames:   extractCookieNames(hdr),
				})
			}
			u = next
			continue
		}
		normCT := normalizeCT(hdr.Get("Content-Type"))
		res := FetchResult{
			Body:          body,
			ContentType:   normCT,
			FinalURL:      u.String(),
			StatusCode:    status,
			RedirectTrace: trace,
			contentType:   hdr.Get("Content-Type"),
			modified:      hdr.Get("Last-Modified"),
			answered:      answeredAt(hdr, c.now()),
		}
		if status < 200 || status > 299 {
			if !allowNon2xx {
				return FetchResult{}, statusError(status, hdr, c.now(), fmt.Errorf("%s: status %d", u.String(), status))
			}
			if trace != nil {
				trace.Hops = append(trace.Hops, RedirectHop{
					Hop:            hop + 1,
					URL:            u.String(),
					Status:         status,
					Mechanism:      "final_response",
					ContentType:    normCT,
					SetCookieNames: extractCookieNames(hdr),
				})
				trace.FinalURL = u.String()
				trace.HopCount = len(trace.Hops)
				trace.Complete = true
			}
			return res, nil
		}
		text, from := res.Text()
		if followRefresh && IsHTMLDocument(normCT, text) {
			// A page that sends its reader on at once is a redirect written in HTML. The target is
			// one more hop: the same hop limit, loop check, robots.txt check and target rules.
			if target, ok := instantRefreshTarget(text, from, u); ok {
				next, err := c.redirectTarget(u, target, status)
				if err != nil {
					return FetchResult{}, err
				}
				u = next
				continue
			}
		}
		if trace != nil {
			trace.Hops = append(trace.Hops, RedirectHop{
				Hop:            hop + 1,
				URL:            u.String(),
				Status:         status,
				Mechanism:      "final_response",
				ContentType:    normCT,
				SetCookieNames: extractCookieNames(hdr),
			})
			trace.FinalURL = u.String()
			trace.HopCount = len(trace.Hops)
			trace.Complete = true
			if normCT == "" || strings.Contains(normCT, "html") {
				trace.MetaRefreshTargets, trace.JSRedirectIndicators = InspectHTMLRedirects(text, u.String())
			}
		}
		if hop == 0 {
			res.ETag = strings.TrimSpace(hdr.Get("ETag"))
			res.LastModified = strings.TrimSpace(hdr.Get("Last-Modified"))
		}
		return res, nil
	}
	return FetchResult{}, failed(OutcomeFailedPermanent, ReasonRedirectRefused, 0, fmt.Errorf("%s: redirect limit reached", rawURL))
}

// Fetch retrieves rawURL while enforcing robots.txt, per-origin politeness, redirect validation,
// and maxBytes (defaulting to MaxBytes when maxBytes <= 0). Returns body, MIME content type, and
// final URL after any redirects.
func (c *Client) Fetch(ctx context.Context, rawURL string, maxBytes int) ([]byte, string, string, error) {
	res, err := c.FetchConditional(ctx, rawURL, maxBytes, "", "")
	if err != nil {
		return nil, "", "", err
	}
	return res.Body, res.ContentType, res.FinalURL, nil
}

// Get fetches url under the default MaxBytes ceiling, enforcing robots.txt and per-origin politeness.
func Get(url string) ([]byte, string, error) {
	body, ct, _, err := GetWithLimit(url, MaxBytes)
	return body, ct, err
}

// GetWithLimit fetches url enforcing robots.txt, per-origin politeness, and maxBytes (default MaxBytes when <= 0).
// Returns the raw body, normalized MIME content type, and final URL after redirects.
func GetWithLimit(rawURL string, maxBytes int) ([]byte, string, string, error) {
	return DefaultClient.Fetch(context.Background(), rawURL, maxBytes)
}

// Shape turns a fetched body into stored text. "raw" keeps it; "page" strips HTML to text;
// "links" extracts normalized, sorted hyperlinks; "feed" renders RSS or Atom entries as text;
// "json" re-indents so one line holds one key.
func Shape(shape string, body []byte, contentType string) ([]byte, string) {
	return ShapeWithBase(shape, body, contentType, "")
}

// ShapeWithBase turns a fetched body into stored text, using baseURL to resolve relative links
// when shape is "links" or "components".
func ShapeWithBase(shape string, body []byte, contentType, baseURL string) ([]byte, string) {
	out, mime, err := ShapeWithContext(context.Background(), shape, body, "", contentType, baseURL, false, nil)
	if err != nil {
		return body, contentType
	}
	return out, mime
}

// ShapeWithContext shapes a fetched response body with explicit context, render representation,
// and optional parser module selection (for shape="components"). body is in UTF-8, read in the
// encoding from (FetchResult.Text), unless shape is "raw".
func ShapeWithContext(ctx context.Context, shape string, body []byte, from, contentType, baseURL string, rendered bool, parsers []string) ([]byte, string, error) {
	if shape == "components" {
		opts := pagecomp.DefaultOptions()
		if len(parsers) > 0 {
			sel, err := pagecomp.ParseModuleSelection(parsers)
			if err != nil {
				return nil, "", err
			}
			opts.Modules = &sel
			opts.StaticScriptSyntax = sel.ScriptSyntax
		}
		rep := pagecomp.RepHTTPHTML
		if rendered {
			rep = pagecomp.RepRenderedDOM
		}
		doc, err := pagecomp.Extract(ctx, pagecomp.Input{
			Body:           body,
			DocumentURL:    baseURL,
			ContentType:    contentType,
			Charset:        from,
			Representation: rep,
		}, opts)
		if err != nil {
			return nil, "", err
		}
		out, err := doc.MarshalCanonical()
		if err != nil {
			return nil, "", err
		}
		return out, "application/json", nil
	}
	if shape == "feed" {
		if out, err := Feed(body); err == nil {
			return out, "text/plain", nil
		}
		return body, contentType, nil
	}
	if shape == "json" {
		// indented so that a line is a key: grep finds one value, not the whole document
		var buf bytes.Buffer
		if err := json.Indent(&buf, body, "", " "); err == nil {
			return buf.Bytes(), "application/json", nil
		}
		return body, contentType, nil
	}
	if shape == "links" {
		if contentType == "" || strings.Contains(strings.ToLower(contentType), "html") {
			return Links(body, from, baseURL), "text/plain", nil
		}
		return body, contentType, nil
	}
	if shape != "page" || !strings.Contains(strings.ToLower(contentType), "html") {
		if contentType == "" {
			contentType = "text/plain"
		}
		return body, contentType, nil
	}
	return []byte(HTMLToText(string(body))), "text/plain", nil
}

func isBoilerplateTag(tag string) bool {
	switch tag {
	case "script", "style", "noscript", "svg", "head", "nav", "footer", "template":
		return true
	default:
		return false
	}
}

// keptFromReaders reports whether the page keeps an element from its readers: the element is
// marked hidden, and nothing on the page can show it. A script can show any part of a page (a
// framework sends the article itself in a hidden element and moves it into place), and which part
// it showed only a browser knows, so a page with a script keeps all its text. A part that a link
// or a control of the page names, or that lies in one, stays as well: a reader can be sent there.
func keptFromReaders(n *html.Node, page func() openings) bool {
	state, marked := attrValue(n, "hidden")
	if !marked || strings.EqualFold(state, "until-found") || n.Data == "html" || n.Data == "body" {
		return false
	}
	open := page()
	if open.script {
		return false
	}
	for p := n; p != nil; p = p.Parent {
		if id, _ := attrValue(p, "id"); id != "" && open.named[id] {
			return false
		}
	}
	return true
}

// openings are the means a page has to show an element it marks hidden.
type openings struct {
	script bool            // it holds a script: an element, a handler or a javascript: link
	named  map[string]bool // the ids its links and controls name
}

func openingsOf(doc *html.Node) openings {
	open := openings{named: map[string]bool{}}
	for n := range doc.Descendants() {
		if n.Type != html.ElementNode {
			continue
		}
		if n.Data == "script" {
			kind, _ := attrValue(n, "type")
			open.script = open.script || pagecomp.ScriptKind(kind) == "javascript"
		}
		for _, a := range n.Attr {
			value := strings.TrimSpace(a.Val)
			switch {
			case strings.HasPrefix(a.Key, "on"), a.Key == "href" && hasPrefixFold(value, "javascript:"):
				open.script = true
			case a.Key == "href":
				// What stands in front of the name is not compared: the reader is not told the
				// address of the page. A browser looks for the name as written, then unescaped.
				if _, id, ok := strings.Cut(value, "#"); ok {
					open.named[id] = true
					if plain, err := url.PathUnescape(id); err == nil {
						open.named[plain] = true
					}
				}
			case a.Key == "aria-controls":
				for _, id := range strings.Fields(value) {
					open.named[id] = true
				}
			}
		}
	}
	return open
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func isBlockTag(tag string) bool {
	switch tag {
	case "p", "div", "br", "li", "ul", "ol", "h1", "h2", "h3", "h4", "h5", "h6",
		"tr", "td", "th", "table", "section", "article", "aside", "header", "main", "pre",
		"blockquote", "hr", "dt", "dd":
		return true
	default:
		return false
	}
}

// HTMLToText parses HTML5 with golang.org/x/net/html, strips dynamic boilerplate
// (HTML comments, script, style, noscript, svg, head, nav, footer, template), an <aside> that
// stands beside the page (asides) and what the page keeps from its readers (keptFromReaders), and
// emits normalized visible text so boilerplate-only changes hash identically (R-21).
func HTMLToText(s string) string {
	doc, err := html.Parse(strings.NewReader(s))
	if err != nil {
		return "\n"
	}
	page := sync.OnceValue(func() openings { return openingsOf(doc) })
	marks := sync.OnceValue(func() asides { return asidesOf(doc) })
	leftOut := func(n *html.Node) bool { return isBoilerplateTag(n.Data) || keptFromReaders(n, page) }
	unplaced := false // an <aside> is in the text and the page marks no main part
	text := visibleText(doc, func(n *html.Node) bool {
		if leftOut(n) {
			return true
		}
		if n.Data != "aside" {
			return false
		}
		beside := marks().beside(n, leftOut)
		unplaced = unplaced || !beside && marks().part == ""
		return beside
	})
	if unplaced {
		// While the rest of such a page is still a script's empty shell, its <aside> is no sign that
		// the page is there: it stands beside what the script will build. A rest without a word is
		// one whatever the number of links, for they stand in the <aside> or the navigation.
		rest := visibleText(doc, func(n *html.Node) bool { return leftOut(n) || n.Data == "aside" })
		if c := countHTML(s, rest); c.IsThinShell() || c.VisibleTextBytes == 0 && c.ScriptCount > 0 {
			return rest
		}
	}
	return text
}

// visibleText is the text of a document without the elements that are left out, with a line of its
// own for each block and no more than one empty line in a row.
func visibleText(doc *html.Node, leftOut func(*html.Node) bool) string {
	var out strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		switch n.Type {
		case html.CommentNode, html.DoctypeNode:
			return
		case html.ElementNode:
			if leftOut(n) {
				return
			}
			block := isBlockTag(strings.ToLower(n.Data))
			if block {
				out.WriteByte('\n')
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
			if block {
				out.WriteByte('\n')
			}
		case html.TextNode:
			if strings.TrimSpace(n.Data) == "" {
				out.WriteByte(' ')
				return
			}
			out.WriteString(n.Data)
		default:
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
		}
	}
	walk(doc)
	txt := reSpaces.ReplaceAllString(out.String(), " ")
	lines := strings.Split(txt, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	txt = strings.Join(lines, "\n")
	txt = reLines.ReplaceAllString(txt, "\n\n")
	trimmed := strings.TrimSpace(txt)
	if trimmed == "" {
		return "\n"
	}
	return trimmed + "\n"
}
