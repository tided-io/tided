package fetch

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tided-io/tided/internal/netguard"
)

func statusResponse(status int, headers map[string]string, body string) *http.Response {
	resp := textResponse(status, "text/html", body)
	for k, v := range headers {
		resp.Header.Set(k, v)
	}
	return resp
}

func TestWorkerClassifiesHTTPStatuses(t *testing.T) {
	for _, tc := range []struct {
		status     int
		headers    map[string]string
		class      string
		reason     string
		retryAfter int
	}{
		{401, nil, OutcomeFailedPermanent, ReasonAuthRequired, 0},
		{403, nil, OutcomeFailedPermanent, ReasonForbidden, 0},
		{404, nil, OutcomeFailedPermanent, ReasonNotFound, 0},
		{407, nil, OutcomeFailedPermanent, ReasonAuthRequired, 0},
		{408, nil, OutcomeFailedRetryable, ReasonTimeout, 0},
		{410, nil, OutcomeFailedPermanent, ReasonGone, 0},
		{418, nil, OutcomeFailedPermanent, ReasonHTTPClientError, 0},
		{425, nil, OutcomeFailedRetryable, ReasonTooEarly, 0},
		{429, nil, OutcomeFailedRetryable, ReasonRateLimited, 0},
		{429, map[string]string{"Retry-After": "120"}, OutcomeFailedRetryable, ReasonRateLimited, 120},
		{451, nil, OutcomeFailedPermanent, ReasonLegalBlock, 0},
		{500, nil, OutcomeFailedRetryable, ReasonServerError, 0},
		{503, map[string]string{"Retry-After": "Fri, 01 Dec 2026 00:01:30 GMT"}, OutcomeFailedRetryable, ReasonServerError, 90},
		{503, map[string]string{"Retry-After": "soon"}, OutcomeFailedRetryable, ReasonServerError, 0},
		{503, map[string]string{"Retry-After": "999999999"}, OutcomeFailedRetryable, ReasonServerError, maxRetryAfterS},
		// Retry-After is read only where the status defines it.
		{500, map[string]string{"Retry-After": "30"}, OutcomeFailedRetryable, ReasonServerError, 0},
	} {
		c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/robots.txt" {
				return textResponse(404, "text/plain", ""), nil
			}
			return statusResponse(tc.status, tc.headers, "<html><body>refused</body></html>"), nil
		})
		resp := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.org/x", Shape: "page"})
		want := fmt.Sprintf("https://example.org/x: status %d", tc.status)
		if resp.Error != want {
			t.Errorf("status %d: error = %q, want the unchanged message %q", tc.status, resp.Error, want)
		}
		if resp.Outcome != tc.class || resp.Reason != tc.reason || resp.Status != tc.status || resp.RetryAfterS != tc.retryAfter {
			t.Errorf("status %d %v: outcome=%q reason=%q status=%d retry_after_s=%d, want %q %q %d %d",
				tc.status, tc.headers, resp.Outcome, resp.Reason, resp.Status, resp.RetryAfterS, tc.class, tc.reason, tc.status, tc.retryAfter)
		}
		if len(resp.Files) != 0 {
			t.Errorf("status %d: a failed fetch returned %d file(s)", tc.status, len(resp.Files))
		}
	}
}

func TestWorkerClassifiesRobotsAndLocalFailures(t *testing.T) {
	run := func(robotsStatus int, robotsBody, path string, maxBytes int) WorkerResponse {
		c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/robots.txt" {
				return textResponse(robotsStatus, "text/plain", robotsBody), nil
			}
			return textResponse(200, "text/html", "<html><body><main>"+strings.Repeat("kept words ", 80)+"</main></body></html>"), nil
		})
		return ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.org" + path, Shape: "page", MaxBytes: maxBytes})
	}
	for _, tc := range []struct {
		name         string
		resp         WorkerResponse
		class        string
		reason       string
		status       int
		messageParts string
	}{
		{"robots disallow", run(200, "User-agent: *\nDisallow: /private/\n", "/private/a", 0), OutcomeFailedPermanent, ReasonRobotsDisallow, 0, "disallowed by robots.txt"},
		{"robots 403", run(403, "no", "/a", 0), OutcomeFailedPermanent, ReasonRobotsUnreach, 403, "robots check"},
		{"robots 503", run(503, "no", "/a", 0), OutcomeFailedRetryable, ReasonRobotsUnreach, 503, "robots check"},
		{"crawl-delay over limit", run(200, "User-agent: *\nCrawl-delay: 86400\n", "/a", 0), OutcomeFailedConfig, ReasonCrawlDelay, 0, "crawl-delay"},
		{"over bytes_per_fetch", run(404, "", "/a", 64), OutcomeFailedConfig, ReasonTooLarge, 0, "bytes_per_fetch"},
	} {
		if tc.resp.Outcome != tc.class || tc.resp.Reason != tc.reason || tc.resp.Status != tc.status || !strings.Contains(tc.resp.Error, tc.messageParts) {
			t.Errorf("%s: outcome=%q reason=%q status=%d error=%q, want %q %q %d containing %q",
				tc.name, tc.resp.Outcome, tc.resp.Reason, tc.resp.Status, tc.resp.Error, tc.class, tc.reason, tc.status, tc.messageParts)
		}
	}

	// Request options the worker rejects are config failures and reach no network.
	requests := 0
	c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
		requests++
		return textResponse(200, "text/html", "<html></html>"), nil
	})
	for _, req := range []WorkerRequest{
		{Source: "ftp://example.org/x", Shape: "page"},
		{Source: "https://user:pw@example.org/x", Shape: "page"},
		{Source: "https://example.org/x", Shape: "page", Driver: "Not A Slug"},
		{Source: "https://example.org/x", Shape: "page", Capture: "everything"},
		{Source: "https://example.org/x", Shape: "page", Tools: []string{"keylogger"}},
		{Source: "https://example.org/x", Shape: "pages", Capture: CapturePackage},
	} {
		resp := ExecuteWorkerWithClient(context.Background(), c, req)
		if resp.Outcome != OutcomeFailedConfig || resp.Reason != ReasonInvalidRequest || resp.Error == "" {
			t.Errorf("%+v: outcome=%q reason=%q error=%q, want failed_config invalid_request", req, resp.Outcome, resp.Reason, resp.Error)
		}
	}
	if requests != 0 {
		t.Errorf("rejected requests reached the network %d time(s)", requests)
	}
}

func TestWorkerClassifiesRedirectRefusals(t *testing.T) {
	for _, tc := range []struct {
		name     string
		location func(*http.Request) string
	}{
		{"loop", func(r *http.Request) string { return r.URL.Path }},
		{"https to http", func(*http.Request) string { return "http://example.org/plain" }},
		{"missing location", func(*http.Request) string { return "" }},
		{"blocked target", func(*http.Request) string { return "https://127.0.0.1/admin" }},
	} {
		c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/robots.txt" {
				return textResponse(404, "text/plain", ""), nil
			}
			resp := redirectResponse(302, tc.location(r))
			if tc.location(r) == "" {
				resp.Header.Del("Location")
			}
			return resp, nil
		})
		c.NetPolicy = &netguard.Policy{}
		resp := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.org/start", Shape: "page"})
		if resp.Outcome != OutcomeFailedPermanent || resp.Reason != ReasonRedirectRefused {
			t.Errorf("%s: outcome=%q reason=%q error=%q, want failed_permanent redirect_refused", tc.name, resp.Outcome, resp.Reason, resp.Error)
		}
	}
}

func TestClassifyErrorByGoType(t *testing.T) {
	dns := &net.DNSError{Err: "no such host", Name: "nowhere.example", IsNotFound: true}
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	for _, tc := range []struct {
		name   string
		err    error
		class  string
		reason string
	}{
		{"nil", nil, "", ""},
		{"deadline", fmt.Errorf("fetch: %w", context.DeadlineExceeded), OutcomeFailedRetryable, ReasonTimeout},
		{"dns", &url.Error{Op: "Get", URL: "https://nowhere.example/", Err: &net.OpError{Op: "dial", Err: dns}}, OutcomeFailedRetryable, ReasonDNSFailure},
		{"refused", &url.Error{Op: "Get", URL: "https://example.org/", Err: refused}, OutcomeFailedRetryable, ReasonConnectionFailed},
		{"unknown authority", &url.Error{Op: "Get", URL: "https://example.org/", Err: x509.UnknownAuthorityError{}}, OutcomeFailedPermanent, ReasonTLSFailure},
		{"hostname mismatch", fmt.Errorf("tls: %w", x509.HostnameError{Host: "example.org"}), OutcomeFailedPermanent, ReasonTLSFailure},
		{"no browser", fmt.Errorf("render: %w", ErrNoBrowser), OutcomeFailedConfig, ReasonNoBrowser},
		{"blocked host", fmt.Errorf("https://127.0.0.1/: %w", netguard.ValidateHost("127.0.0.1", netguard.Policy{})), OutcomeFailedConfig, ReasonBlockedHost},
		{"plain text", errors.New("HTTP 404 Not Found"), OutcomeFailedRetryable, ReasonUnclassified},
		// The first typed error in the chain wins over a later Go type.
		{"typed then deadline", failed(OutcomeFailedPermanent, ReasonNotFound, 404, fmt.Errorf("x: %w", context.DeadlineExceeded)), OutcomeFailedPermanent, ReasonNotFound},
	} {
		class, reason, _, _ := ClassifyError(tc.err)
		if class != tc.class || reason != tc.reason {
			t.Errorf("%s: class=%q reason=%q, want %q %q", tc.name, class, reason, tc.class, tc.reason)
		}
	}
	if _, err := ResolveExternalDriver("nosuchdriver-zz"); err == nil {
		t.Fatal("expected a missing driver error")
	} else if class, reason, _, _ := ClassifyError(err); class != OutcomeFailedConfig || reason != ReasonDriverMissing {
		t.Errorf("missing driver: class=%q reason=%q", class, reason)
	}
	// failed() keeps an existing classification instead of stacking a second one.
	inner := failed(OutcomeFailedPermanent, ReasonGone, 410, errors.New("gone"))
	if outer := failed(OutcomeFailedRetryable, ReasonServerError, 500, inner); outer != inner {
		t.Errorf("failed() replaced an existing typed error")
	}
}

func TestErrorFromResponseCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resp   WorkerResponse
		class  string
		reason string
		status int
		retry  int
	}{
		{"error text only", WorkerResponse{Error: "HTTP 404 Not Found"}, OutcomeFailedRetryable, ReasonUnclassified, 0, 0},
		{"status only", WorkerResponse{Error: "navigation failed", Status: 404}, OutcomeFailedPermanent, ReasonNotFound, 404, 0},
		{"status 200 with an error", WorkerResponse{Error: "selector never appeared", Status: 200}, OutcomeFailedRetryable, ReasonUnclassified, 200, 0},
		{"typed permanent", WorkerResponse{Error: "blocked", Outcome: OutcomeFailedPermanent, Reason: ReasonForbidden, Status: 403}, OutcomeFailedPermanent, ReasonForbidden, 403, 0},
		{"typed without reason", WorkerResponse{Error: "x", Outcome: OutcomeFailedConfig}, OutcomeFailedConfig, ReasonUnclassified, 0, 0},
		{"reason outside the set", WorkerResponse{Error: "x", Outcome: OutcomeFailedPermanent, Reason: "captcha_wall", Status: 403}, OutcomeFailedPermanent, ReasonUnclassified, 403, 0},
		{"outcome outside the set", WorkerResponse{Error: "x", Outcome: "catastrophe", Reason: "meltdown"}, OutcomeFailedRetryable, ReasonUnclassified, 0, 0},
		{"success outcome with an error", WorkerResponse{Error: "x", Outcome: OutcomeFetched}, OutcomeFailedRetryable, ReasonUnclassified, 0, 0},
		{"retry-after bounded", WorkerResponse{Error: "x", Outcome: OutcomeFailedRetryable, Reason: ReasonRateLimited, Status: 429, RetryAfterS: 1 << 30}, OutcomeFailedRetryable, ReasonRateLimited, 429, maxRetryAfterS},
		{"negative retry-after", WorkerResponse{Error: "x", Outcome: OutcomeFailedRetryable, Reason: ReasonRateLimited, RetryAfterS: -5}, OutcomeFailedRetryable, ReasonRateLimited, 0, 0},
	} {
		err := ErrorFromResponse(tc.resp)
		var fe *FetchError
		if !errors.As(err, &fe) {
			t.Fatalf("%s: not a *FetchError: %v", tc.name, err)
		}
		if fe.Class != tc.class || fe.Reason != tc.reason || fe.Status != tc.status || fe.RetryAfterS != tc.retry || fe.Error() != tc.resp.Error {
			t.Errorf("%s: %+v (message %q), want %q %q %d %d", tc.name, fe, fe.Error(), tc.class, tc.reason, tc.status, tc.retry)
		}
	}
	if err := ErrorFromResponse(WorkerResponse{Outcome: OutcomeFetched}); err != nil {
		t.Errorf("a response without error text produced %v", err)
	}

	// A failure outcome is a failure even when the driver sent no error text.
	silent := normalizeResponse(WorkerResponse{Outcome: OutcomeFailedPermanent, Reason: ReasonForbidden, Status: 403})
	if err := ErrorFromResponse(silent); err == nil || silent.Error == "" {
		t.Errorf("a failure outcome without error text was read as success: %+v", silent)
	}
	// A success keeps only vocabulary the keeper knows.
	for _, tc := range []struct {
		in, wantOutcome, wantReason string
		reason                      string
	}{
		{"teleported", "", "", "warp"},
		{OutcomeFetched, OutcomeFetched, "", "stale_reason"},
		{OutcomeIncomplete, OutcomeIncomplete, ReasonUnclassified, "captcha_wall"},
		{OutcomeIncomplete, OutcomeIncomplete, ReasonThinShell, ReasonThinShell},
	} {
		got := normalizeResponse(WorkerResponse{Outcome: tc.in, Reason: tc.reason})
		if got.Outcome != tc.wantOutcome || got.Reason != tc.wantReason || got.Error != "" {
			t.Errorf("normalize(%q, %q) = %q, %q, error %q; want %q, %q", tc.in, tc.reason, got.Outcome, got.Reason, got.Error, tc.wantOutcome, tc.wantReason)
		}
	}
}

func TestSignalsAndAssessment(t *testing.T) {
	rich := "<html><head><title>T</title><script src=/a.js></script></head><body><main><h1>Fares</h1>" +
		strings.Repeat("<p>Kept paragraph of real page text that a reader would want.</p>", 12) +
		`<a href="/one">one</a><a href="/two">two</a><a href="/three">three</a><a>no href</a><a href="  ">blank</a></main></body></html>`
	shell := `<!doctype html><html><head><script src="/app.js"></script><script>boot()</script></head><body><div></div><noscript></noscript></body></html>`
	short := `<html><body><p>Closed today.</p></body></html>`
	manyLinksNoText := `<html><head><script>x()</script></head><body><a href="/a">a</a><a href="/b">b</a><a href="/c">c</a></body></html>`
	// A short page that holds its facts as data: nothing in it is left for a browser to run.
	dataOnly := `<html><head><script type="application/ld+json">{"@type":"Event","name":"Open day"}</script>` +
		`<script type="application/json" id="state">{"open":true}</script><script type="text/template"><li></li></script></head>` +
		`<body><h1>Open day</h1><p>Saturday, ten to four.</p></body></html>`
	dataAndModule := `<html><head><script type="application/ld+json">{"@type":"Event"}</script>` +
		`<script type="MODULE" src="/app.js"></script></head><body><div id="app"></div></body></html>`

	counts := CountHTML([]byte(rich))
	if counts.ScriptCount != 1 || counts.LinkCount != 3 || counts.VisibleTextBytes < ThinShellMaxVisibleBytes || counts.IsThinShell() {
		t.Fatalf("rich page counts: %+v", counts)
	}
	if c := CountHTML([]byte(shell)); c.ScriptCount != 2 || c.LinkCount != 0 || c.VisibleTextBytes != 0 || !c.IsThinShell() {
		t.Fatalf("shell counts: %+v", c)
	}
	if c := CountHTML([]byte(dataOnly)); c.ScriptCount != 0 || c.IsThinShell() {
		t.Fatalf("a page with data blocks only: %+v, want no script counted", c)
	}
	if c := CountHTML([]byte(dataAndModule)); c.ScriptCount != 1 || !c.IsThinShell() {
		t.Fatalf("a shell with a data block and a module script: %+v, want one script counted", c)
	}
	for typ, want := range map[string]int{
		"": 1, "text/javascript": 1, " Text/JavaScript ": 1, "module": 1, "text/javascript; charset=utf-8": 0,
		"text/jscript": 1, "text/livescript": 1, "application/x-javascript": 1,
		"application/ld+json": 0, "application/json": 0, "importmap": 0, "speculationrules": 0, "application/vnd.x+json": 0,
		"text/template": 0, "text/x-handlebars-template": 0,
	} {
		if c := CountHTML([]byte(`<script type="` + typ + `">x</script>`)); c.ScriptCount != want {
			t.Errorf("script type %q: counted %d, want %d", typ, c.ScriptCount, want)
		}
	}
	// A template is content a page can use later. Its scripts do not run and its links lead nowhere.
	const stored = `<template><script>x()</script><a href="/t">t</a><template><script>x()</script></template><script>x()</script></template>`
	for body, want := range map[string]HTMLSignals{
		stored + `<p>Closed today.</p>`:                                     {VisibleTextBytes: len("Closed today.")},
		stored + `<script>x()</script><a href="/a">a</a>`:                   {VisibleTextBytes: 1, LinkCount: 1, ScriptCount: 1},
		`</template><script>x()</script>` + stored + `<script>x()</script>`: {ScriptCount: 2},
	} {
		if got := CountHTML([]byte(body)); got != want {
			t.Errorf("%s: %+v, want %+v", body, got, want)
		}
	}

	fetchWith := func(ct, body, shape string, render bool) WorkerResponse {
		c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/robots.txt" {
				return textResponse(404, "text/plain", ""), nil
			}
			return textResponse(200, ct, body), nil
		})
		return ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.org/x", Shape: shape, Render: render})
	}
	for _, tc := range []struct {
		name    string
		resp    WorkerResponse
		outcome string
		reason  string
		html    bool
	}{
		{"rich page", fetchWith("text/html; charset=utf-8", rich, "page", false), OutcomeFetched, "", true},
		{"script shell", fetchWith("text/html", shell, "page", false), OutcomeIncomplete, ReasonThinShell, true},
		{"script shell as components", fetchWith("text/html", shell, "components", false), OutcomeIncomplete, ReasonThinShell, true},
		// A short page with no script is a short page, not a shell.
		{"short page without scripts", fetchWith("text/html", short, "page", false), OutcomeFetched, "", true},
		// Data blocks are content the page already holds, not scripts still to run.
		{"short page with data blocks only", fetchWith("text/html", dataOnly, "page", false), OutcomeFetched, "", true},
		{"shell with a data block and a module script", fetchWith("text/html", dataAndModule, "page", false), OutcomeIncomplete, ReasonThinShell, true},
		// Links are content: a script page that lists links is not a shell.
		{"script page with links", fetchWith("text/html", manyLinksNoText, "links", false), OutcomeFetched, "", true},
		{"json for page", fetchWith("application/json", `{"fare": 540}`, "page", false), OutcomeFetched, "", false},
		{"feed for page", fetchWith("application/rss+xml", `<rss><channel><title>t</title></channel></rss>`, "page", false), OutcomeFetched, "", false},
		{"pdf for page", fetchWith("application/pdf", "%PDF-1.7 binary", "page", false), OutcomeIncomplete, ReasonContentMismatch, false},
		{"pdf for raw", fetchWith("application/pdf", "%PDF-1.7 binary", "raw", false), OutcomeFetched, "", false},
		{"empty 200", fetchWith("text/html", "", "page", false), OutcomeIncomplete, ReasonEmptyBody, true},
		{"whitespace only", fetchWith("text/plain", " \n\t ", "page", false), OutcomeIncomplete, ReasonEmptyBody, false},
		{"untyped html", fetchWith("", shell+strings.Repeat(" ", 4), "components", false), OutcomeIncomplete, ReasonThinShell, true},
	} {
		if tc.resp.Error != "" {
			t.Errorf("%s: error %q", tc.name, tc.resp.Error)
			continue
		}
		if tc.resp.Outcome != tc.outcome || tc.resp.Reason != tc.reason {
			t.Errorf("%s: outcome=%q reason=%q signals=%+v, want %q %q", tc.name, tc.resp.Outcome, tc.resp.Reason, tc.resp.Signals, tc.outcome, tc.reason)
		}
		if tc.resp.Signals == nil || (tc.resp.Signals.HTML != nil) != tc.html {
			t.Errorf("%s: signals=%+v, want html counts present=%v", tc.name, tc.resp.Signals, tc.html)
		}
		if tc.resp.Status != 200 {
			t.Errorf("%s: status=%d, want 200", tc.name, tc.resp.Status)
		}
	}

	// A rendered document is reported as it is: the browser has already run.
	rendered := WorkerResponse{Signals: observe([]byte(shell+"<p>hi</p>"), "text/html")}
	assess(&rendered, "page", true, 2)
	if rendered.Outcome != OutcomeFetched || rendered.Reason != "" {
		t.Errorf("rendered short page: outcome=%q reason=%q", rendered.Outcome, rendered.Reason)
	}
	unrendered := WorkerResponse{Signals: observe([]byte(shell+"<p>hi</p>"), "text/html")}
	assess(&unrendered, "page", false, 2)
	if unrendered.Outcome != OutcomeIncomplete || unrendered.Reason != ReasonThinShell {
		t.Errorf("unrendered shell: outcome=%q reason=%q", unrendered.Outcome, unrendered.Reason)
	}
}

func TestNotModifiedIsUnchanged(t *testing.T) {
	c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/robots.txt" {
			return textResponse(404, "text/plain", ""), nil
		}
		return textResponse(304, "", ""), nil
	})
	resp := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.org/x", Shape: "page", ETag: `"v1"`})
	if resp.Error != "" || !resp.NotModified || resp.Outcome != OutcomeUnchanged || resp.Status != 304 {
		t.Fatalf("304: %+v", resp)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for raw, want := range map[string]int{
		"":                              0,
		"0":                             0,
		"15":                            15,
		" 15 ":                          15,
		"-3":                            0,
		"1.5":                           0,
		"Tue, 01 Dec 2026 00:00:45 GMT": 45,
		"Mon, 30 Nov 2026 23:00:00 GMT": 0,
		"tomorrow":                      0,
	} {
		if got := parseRetryAfter(raw, now); got != want {
			t.Errorf("parseRetryAfter(%q) = %d, want %d", raw, got, want)
		}
	}
	// A date has no fraction of a second and the clock has one: the wait ends at the date or after.
	const date = "Tue, 01 Dec 2026 00:00:45 GMT"
	for _, late := range []time.Duration{time.Nanosecond, 300 * time.Millisecond, 700 * time.Millisecond, time.Second - 1} {
		if got := parseRetryAfter(date, now.Add(late)); got != 45 {
			t.Errorf("parseRetryAfter(%q) %s after the full second = %d, want 45", date, late, got)
		}
	}
	if got := parseRetryAfter(date, now.Add(time.Second)); got != 44 {
		t.Errorf("parseRetryAfter(%q) a full second later = %d, want 44", date, got)
	}
}

func TestWorkerReportsCrawlDelay(t *testing.T) {
	for _, tc := range []struct {
		robots string
		status int
		want   int64
	}{
		{"User-agent: *\nCrawl-delay: 2\n", 200, 2000},
		// A refused page still reports the delay, so the next attempt can respect it.
		{"User-agent: *\nCrawl-delay: 5\n", 403, 5000},
		{"User-agent: *\nAllow: /\n", 200, 0},
	} {
		c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/robots.txt" {
				return textResponse(200, "text/plain", tc.robots), nil
			}
			return textResponse(tc.status, "text/html", "<html><body><p>"+strings.Repeat("kept text ", 60)+"</p></body></html>"), nil
		})
		resp := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.org/x", Shape: "page"})
		if resp.CrawlDelayMS != tc.want {
			t.Errorf("robots %q status %d: crawl_delay_ms = %d, want %d (error %q)", tc.robots, tc.status, resp.CrawlDelayMS, tc.want, resp.Error)
		}
	}
}

func TestExternalDriverCannotSetRobotsFacts(t *testing.T) {
	dir := t.TempDir()
	driver := filepath.Join(dir, "tided-driver-claims")
	script := "#!/bin/sh\ncat >/dev/null\nprintf '%s' '{\"files\":[{\"path\":\"index\",\"content\":\"aGk=\"}],\"robots_policy\":\"operator_opt_out\",\"crawl_delay_ms\":1,\"robots\":{\"allowed\":true,\"origin\":\"https://elsewhere.example\"}}'\n"
	if err := os.WriteFile(driver, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TIDED_DRIVER_CLAIMS", driver)
	freshPacer(t) // the 3 s Crawl-delay below spaces the dispatch from the precheck
	precheck := func(_ context.Context, req WorkerRequest) (WorkerResponse, error) {
		return WorkerResponse{Robots: &RobotsVerdict{Origin: "https://example.org", Allowed: true, Outcome: RobotsOutcomeExplicitAllow, CrawlDelayMS: 3000}}, nil
	}
	resp, err := runWorkerGated(context.Background(), "", WorkerRequest{Source: "https://example.org/x", Shape: "page", Driver: "claims", HostIntervalMS: 1}, precheck)
	if err != nil {
		t.Fatalf("runWorkerGated: %v", err)
	}
	if resp.RobotsPolicy != "" || resp.Robots != nil || resp.RobotsAll != nil || resp.CrawlDelayMS != 3000 {
		t.Fatalf("driver-supplied robots facts were kept: policy=%q robots=%+v crawl_delay_ms=%d", resp.RobotsPolicy, resp.Robots, resp.CrawlDelayMS)
	}
}

func TestAnHTMLDocumentIsKnownByItsTypeOrWithoutOneByItsStart(t *testing.T) {
	const page = "<!doctype html><p>Open day</p>"
	for _, tc := range []struct {
		contentType, body string
		want              bool
	}{
		{"text/html", page, true},
		{"Text/HTML; charset=UTF-8", page, true},
		{"application/xhtml+xml; charset=utf-8", page, true},
		{"", page, true},
		{"", "Open day", false},
		{"text/markdown; charset=utf-8", page, false},
		{"image/svg+xml", page, false},
	} {
		if got := IsHTMLDocument(tc.contentType, []byte(tc.body)); got != tc.want {
			t.Errorf("type %q, body %q: %v, want %v", tc.contentType, tc.body, got, tc.want)
		}
	}
}
