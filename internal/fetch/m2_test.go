package fetch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tided-io/tided/internal/store"
)

func TestM2BoilerplateStrippedChangeDetection(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	m := store.Module{Project: "m2bp", Name: "doc", Source: "https://example.invalid/doc", Schedule: "1h", Shape: "page"}
	if err := store.Add(m); err != nil {
		t.Fatalf("store.Add: %v", err)
	}

	v1HTML := `<!doctype html><html><head><title>Ignored Title</title><style>.a{color:red}</style></head>
<body>
<!-- build-id: 1001 -->
<nav><a href="/">Home</a> <span>Logged in 09:00</span></nav>
<header><h1>Section 63 Standard Deduction</h1></header>
<article><p>Basic amount is 14600 for 2024.</p></article>
<aside>Sponsored sidebar v1</aside>
<footer>Generated 2026-11-30T00:00:00Z</footer>
<script>window.__nonce="abc123";</script>
</body></html>`

	// Mutate ONLY boilerplate (comment, nav, aside, footer timestamp, script nonce, style).
	v1BoilerplateMutated := `<!doctype html><html><head><title>Different Title</title><style>.a{color:blue}</style></head>
<body>
<!-- build-id: 9999 -->
<nav><a href="/">Home</a> <span>Logged in 23:59</span></nav>
<header><h1>Section 63 Standard Deduction</h1></header>
<article><p>Basic amount is 14600 for 2024.</p></article>
<aside>Different sidebar v2</aside>
<footer>Generated 2026-12-01T12:34:56Z</footer>
<script>window.__nonce="zzz999";</script>
</body></html>`

	// Mutate real article text.
	v2BodyChanged := strings.Replace(v1BoilerplateMutated, "14600 for 2024", "15000 for 2025", 1)

	t1, _ := ShapeWithBase("page", []byte(v1HTML), "text/html", m.Source)
	t1Mut, _ := ShapeWithBase("page", []byte(v1BoilerplateMutated), "text/html", m.Source)
	t2, _ := ShapeWithBase("page", []byte(v2BodyChanged), "text/html", m.Source)

	if string(t1) != string(t1Mut) {
		t.Fatalf("boilerplate-only mutation changed shaped text:\n--- v1 ---\n%s\n--- mut ---\n%s", t1, t1Mut)
	}
	if strings.Contains(string(t1), "Sponsored sidebar") || strings.Contains(string(t1), "Generated 2026") || strings.Contains(string(t1), "Logged in") {
		t.Fatalf("boilerplate leaked into shaped text:\n%s", t1)
	}
	if !strings.Contains(string(t1), "Section 63 Standard Deduction") || !strings.Contains(string(t1), "14600 for 2024") {
		t.Fatalf("main heading/article text lost:\n%s", t1)
	}

	changed1, err := store.Put(m.Project, m.Name, t1, "text/plain")
	if err != nil || !changed1 {
		t.Fatalf("initial store.Put: changed=%v err=%v", changed1, err)
	}
	changedMut, err := store.Put(m.Project, m.Name, t1Mut, "text/plain")
	if err != nil || changedMut {
		t.Fatalf("boilerplate-only change must not create a new version: changed=%v err=%v", changedMut, err)
	}
	st1 := store.GetState(m.Project, m.Name)
	if st1.Versions != 1 || !st1.ChangedSince.IsZero() {
		t.Fatalf("expected versions=1 and zero changed_since after boilerplate-only update, got %+v", st1)
	}

	changed2, err := store.Put(m.Project, m.Name, t2, "text/plain")
	if err != nil || !changed2 {
		t.Fatalf("real body update should create version 2: changed=%v err=%v", changed2, err)
	}
	st2 := store.GetState(m.Project, m.Name)
	if st2.Versions != 2 || st2.ChangedSince.IsZero() {
		t.Fatalf("expected versions=2 and changed_since set, got %+v", st2)
	}

	// HTML5 allows omitting </head>: HTMLToText must not swallow <body> when </head> is absent.
	noCloseHead := `<html><head><title>Drop Head</title><body><p>Visible Body After Implicit Head Close</p></body></html>`
	gotNoClose := HTMLToText(noCloseHead)
	if !strings.Contains(gotNoClose, "Visible Body After Implicit Head Close") || strings.Contains(gotNoClose, "Drop Head") {
		t.Fatalf("HTML5 missing </head> mishandled: got %q", gotNoClose)
	}
}

func TestM2PagesCrawlRobotsRateLimitAndUserAgent(t *testing.T) {
	var requested []string
	var seenUA []string
	c, _, sleeps := newTestClient(func(r *http.Request) (*http.Response, error) {
		requested = append(requested, r.URL.Path)
		seenUA = append(seenUA, r.Header.Get("User-Agent"))
		if r.URL.Path == "/robots.txt" {
			// Disallow /docs/private/ — inside both seed prefix (/docs/) and Include (^/docs/)
			// so ONLY robots.txt enforcement blocks it (non-vacuous).
			return textResponse(http.StatusOK, "text/plain", "User-agent: *\nDisallow: /docs/private/\n"), nil
		}
		if r.URL.Path == "/docs/index.html" {
			var sb strings.Builder
			sb.WriteString("<html><body><h1>Docs Index</h1>")
			sb.WriteString(`<a href="/docs/private/secret.html">Secret Inside Docs Prefix</a>`)
			sb.WriteString(`<a href="/docs/manual.pdf">PDF</a>`)
			sb.WriteString(`<a href="https://other.invalid/offsite">Offsite</a>`)
			for i := 1; i <= 19; i++ {
				fmt.Fprintf(&sb, `<a href="/docs/p%02d.html">Page %d</a>`, i, i)
			}
			sb.WriteString("</body></html>")
			return textResponse(http.StatusOK, "text/html", sb.String()), nil
		}
		if strings.HasPrefix(r.URL.Path, "/docs/p") && strings.HasSuffix(r.URL.Path, ".html") {
			return textResponse(http.StatusOK, "text/html", "<html><body><p>Body "+r.URL.Path+"</p></body></html>"), nil
		}
		return textResponse(http.StatusNotFound, "text/plain", "not found"), nil
	})
	c.MinInterval = 50 * time.Millisecond

	files, err := c.CrawlPages(context.Background(), "https://example.invalid/docs/index.html", PagesOptions{
		MaxBytes: 64 << 10,
		MaxPages: 25,
		Include:  []string{`^/docs/`},
		Exclude:  []string{`\.pdf$`},
	})
	if err != nil {
		t.Fatalf("CrawlPages: %v", err)
	}
	if len(files) != 20 {
		t.Fatalf("expected 20 allowed docs pages, got %d", len(files))
	}
	for _, p := range requested {
		if strings.HasPrefix(p, "/docs/private/") {
			t.Fatalf("robots-disallowed path %q was requested", p)
		}
		if strings.HasSuffix(p, ".pdf") {
			t.Fatalf("excluded path %q was requested", p)
		}
	}
	for _, ua := range seenUA {
		if ua != UserAgent || !strings.Contains(ua, "TIDED") {
			t.Fatalf("unexpected User-Agent %q (want %q)", ua, UserAgent)
		}
	}
	// 1 robots.txt + 20 pages = 21 HTTP calls -> at least 20 inter-request sleeps of 50ms.
	if len(*sleeps) < 20 {
		t.Fatalf("expected >= 20 rate-limit sleeps for 21 origin requests, got %d", len(*sleeps))
	}
	for _, d := range *sleeps {
		if d < 50*time.Millisecond {
			t.Fatalf("rate-limit sleep %s shorter than configured 50ms", d)
		}
	}
}

func TestM2PerOriginConcurrencyLimit(t *testing.T) {
	var inFlight int32
	var maxSeen int32
	c := NewClient()
	c.MinInterval = time.Millisecond
	c.MaxConcurrent = 1
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	c.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/robots.txt" {
				return textResponse(http.StatusNotFound, "text/plain", ""), nil
			}
			cur := atomic.AddInt32(&inFlight, 1)
			for {
				prev := atomic.LoadInt32(&maxSeen)
				if cur <= prev || atomic.CompareAndSwapInt32(&maxSeen, prev, cur) {
					break
				}
			}
			time.Sleep(10 * time.Millisecond)
			atomic.AddInt32(&inFlight, -1)
			return textResponse(http.StatusOK, "text/plain", "ok"), nil
		}),
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _, _, err := c.Fetch(context.Background(), fmt.Sprintf("https://example.invalid/p%d", idx), 1024)
			if err != nil {
				t.Errorf("Fetch %d: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()
	if got := atomic.LoadInt32(&maxSeen); got != 1 {
		t.Fatalf("max concurrent requests to one origin = %d, want 1", got)
	}

	// With MaxConcurrent=2, waitForOrigin must still space concurrent slots atomically.
	c2 := NewClient()
	c2.MinInterval = 30 * time.Millisecond
	c2.MaxConcurrent = 2
	baseNow := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	c2.Now = func() time.Time { return baseNow }
	var sleepMu sync.Mutex
	var recordedSleeps []time.Duration
	c2.Sleep = func(_ context.Context, d time.Duration) error {
		sleepMu.Lock()
		recordedSleeps = append(recordedSleeps, d)
		sleepMu.Unlock()
		return nil
	}
	var wg2 sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			if err := c2.waitForOrigin(context.Background(), "https://example.invalid"); err != nil {
				t.Errorf("waitForOrigin: %v", err)
			}
		}()
	}
	wg2.Wait()
	// 4 calls at identical clock time must reserve 0, 30ms, 60ms, 90ms -> 3 non-zero sleeps summing to 180ms.
	if len(recordedSleeps) != 3 {
		t.Fatalf("expected 3 spaced sleeps for 4 concurrent calls, got %v", recordedSleeps)
	}
	var total time.Duration
	for _, d := range recordedSleeps {
		total += d
	}
	if total != 180*time.Millisecond {
		t.Fatalf("concurrent waitForOrigin slots collided: sleeps=%v sum=%s want 180ms", recordedSleeps, total)
	}
}

func TestM2PagesCrawlRedirectFilterAndCtxCancel(t *testing.T) {
	c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/robots.txt":
			return textResponse(http.StatusNotFound, "text/plain", ""), nil
		case "/docs/index.html":
			return textResponse(http.StatusOK, "text/html", `<html><body><a href="/docs/redir-out">Out</a><a href="/docs/redir-pdf">PDF</a><a href="/docs/ok.html">OK</a></body></html>`), nil
		case "/docs/redir-out":
			h := http.Header{"Location": {"/other/secret.html"}}
			return &http.Response{StatusCode: http.StatusFound, Header: h, Body: http.NoBody}, nil
		case "/other/secret.html":
			return textResponse(http.StatusOK, "text/html", "<html><body>SECRET_OUTSIDE_PREFIX</body></html>"), nil
		case "/docs/redir-pdf":
			h := http.Header{"Location": {"/docs/manual.pdf"}}
			return &http.Response{StatusCode: http.StatusFound, Header: h, Body: http.NoBody}, nil
		case "/docs/manual.pdf":
			return textResponse(http.StatusOK, "application/pdf", "%PDF-1.7"), nil
		case "/docs/ok.html":
			return textResponse(http.StatusOK, "text/html", "<html><body>OK_PAGE</body></html>"), nil
		default:
			return textResponse(http.StatusNotFound, "text/plain", "nf"), nil
		}
	})
	files, maxRaw, err := c.crawlPagesWithStats(context.Background(), "https://example.invalid/docs/index.html", PagesOptions{
		MaxBytes: 64 << 10,
		MaxPages: 10,
		Include:  []string{`^/docs/`},
		Exclude:  []string{`\.pdf$`},
	})
	if err != nil {
		t.Fatalf("crawlPagesWithStats: %v", err)
	}
	if len(files) != 2 || maxRaw == 0 {
		t.Fatalf("expected only seed + ok.html (redirect outside prefix and to excluded pdf dropped), got %d files (maxRaw=%d): %+v", len(files), maxRaw, files)
	}
	for _, f := range files {
		if strings.Contains(f.Path, "other") || strings.HasSuffix(f.Path, ".pdf") {
			t.Fatalf("redirect bypassed prefix/exclude filter: %q", f.Path)
		}
	}

	// Context cancellation mid-crawl must return context.Canceled, never a partial snapshot.
	ctx, cancel := context.WithCancel(context.Background())
	cCancel, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/robots.txt" {
			return textResponse(http.StatusNotFound, "text/plain", ""), nil
		}
		if r.URL.Path == "/docs/index.html" {
			cancel()
			return textResponse(http.StatusOK, "text/html", `<html><body><a href="/docs/p1.html">p1</a></body></html>`), nil
		}
		return textResponse(http.StatusOK, "text/html", "<html><body>p1</body></html>"), nil
	})
	if _, err := cCancel.CrawlPages(ctx, "https://example.invalid/docs/index.html", PagesOptions{MaxBytes: 64 << 10, MaxPages: 10}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on canceled crawl, got %v", err)
	}
}

func TestM2RenderTierNoBrowserFailsClosedAndFixtureRenders(t *testing.T) {
	c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/robots.txt" {
			return textResponse(http.StatusNotFound, "text/plain", ""), nil
		}
		return textResponse(http.StatusOK, "text/html", "<html><body>PLAIN_HTTP_SHOULD_NOT_BE_USED</body></html>"), nil
	})

	// 1. Missing browser must fail closed with exact ErrNoBrowser, never downgrade to HTTP.
	t.Setenv("TIDED_BROWSER", "none")
	_, _, _, err := c.FetchRendered(context.Background(), "https://example.invalid/app", 64<<10, "")
	if !errors.Is(err, ErrNoBrowser) || err.Error() != "errored: no browser" {
		t.Fatalf("expected errored: no browser, got %v", err)
	}

	// 2. A browser that is there renders the page.
	c, _ = standInChrome(t, "stays")
	dom, ct, _, err := c.FetchRendered(context.Background(), standInAddress, 64<<10, "")
	if err != nil {
		t.Fatalf("FetchRendered with the stand-in browser: %v", err)
	}
	if ct != "text/html" {
		t.Fatalf("expected text/html, got %q", ct)
	}
	shaped, _ := ShapeWithBase("page", dom, ct, standInAddress)
	if !strings.Contains(string(shaped), "JS_HYDRATED_VALUE") || strings.Contains(string(shaped), "menu") {
		t.Fatalf("unexpected rendered+shaped text: %q", string(shaped))
	}
}

func TestM2WorkerProcessIsolationAndCrashContainment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture worker test runs on Unix")
	}
	storeDir := t.TempDir()
	t.Setenv("TIDED_HOME", storeDir)
	m := store.Module{Project: "iso", Name: "site", Source: "https://example.invalid/site", Schedule: "1h", Shape: "page"}
	if err := store.Add(m); err != nil {
		t.Fatalf("store.Add: %v", err)
	}
	origBody := []byte("intact stored content\n")
	if _, err := store.Put(m.Project, m.Name, origBody, "text/plain"); err != nil {
		t.Fatalf("store.Put: %v", err)
	}
	origSum := sha256.Sum256(origBody)
	origHex := hex.EncodeToString(origSum[:])

	// 1. Worker subprocess must NOT inherit TIDED_HOME or HOME and must run in an empty temp dir.
	envCheckWorker := filepath.Join(t.TempDir(), "env-check-worker.sh")
	envCheckBody := `#!/bin/sh
if [ -n "${TIDED_HOME:-}" ] || [ -n "${HOME:-}" ]; then
  echo "LEAKED_ENV" >&2
  exit 99
fi
if [ -n "$(ls -A .)" ]; then
  echo "NON_EMPTY_WORKDIR" >&2
  exit 98
fi
printf '{"files":[{"path":"index","content":"aXNvbGF0ZWQgb2sK","mime_type":"text/plain"}],"final_url":"https://example.invalid/site","content_type":"text/plain","raw_bytes":12}'
`
	if err := os.WriteFile(envCheckWorker, []byte(envCheckBody), 0o755); err != nil {
		t.Fatalf("write env-check worker: %v", err)
	}
	resp, err := RunWorker(context.Background(), envCheckWorker, WorkerRequest{
		Source: m.Source,
		Shape:  "page",
	})
	if err != nil {
		t.Fatalf("isolated env-check worker failed: %v", err)
	}
	if len(resp.Files) != 1 || string(resp.Files[0].Content) != "isolated ok\n" {
		t.Fatalf("unexpected worker response: %+v", resp)
	}

	// 2. Crashing worker (exit 139 simulating SIGSEGV parser crash) leaves store untouched and records error.
	crashWorker := filepath.Join(t.TempDir(), "crash-worker.sh")
	if err := os.WriteFile(crashWorker, []byte("#!/bin/sh\necho 'parser crash' >&2\nexit 139\n"), 0o755); err != nil {
		t.Fatalf("write crash worker: %v", err)
	}
	_, crashErr := RunWorker(context.Background(), crashWorker, WorkerRequest{
		Source: m.Source,
		Shape:  "page",
	})
	if crashErr == nil || !strings.Contains(crashErr.Error(), "fetcher process crashed") {
		t.Fatalf("expected crash containment error, got %v", crashErr)
	}
	store.RecordAttempt(m.Project, m.Name, crashErr)

	// Verify existing stored version is 100% untouched and error is recorded in state.
	gotSHA, _, ok := store.LatestMeta(m.Project, m.Name)
	if !ok || gotSHA != origHex {
		t.Fatalf("store was mutated after worker crash: got sha=%q want=%q", gotSHA, origHex)
	}
	st := store.GetState(m.Project, m.Name)
	if len(st.Errors) == 0 || !strings.Contains(st.Errors[len(st.Errors)-1], "fetcher process crashed") {
		t.Fatalf("expected recorded crash error in module state, got %+v", st.Errors)
	}

	// 3. Oversized worker stdout + noisy stderr must terminate promptly without pipe deadlock.
	floodWorker := filepath.Join(t.TempDir(), "flood-worker.sh")
	floodBody := "#!/bin/sh\npython3 -c 'import sys; sys.stderr.write(\"E\"*65536); sys.stderr.flush(); sys.stdout.write(\"A\"*(6*1024*1024)); sys.stdout.flush()'\n"
	if err := os.WriteFile(floodWorker, []byte(floodBody), 0o755); err != nil {
		t.Fatalf("write flood worker: %v", err)
	}
	start := time.Now()
	_, floodErr := RunWorker(context.Background(), floodWorker, WorkerRequest{
		Source:   m.Source,
		Shape:    "page",
		MaxBytes: 1024,
	})
	if floodErr == nil || !strings.Contains(floodErr.Error(), "exceeded output ceiling") {
		t.Fatalf("expected output ceiling error, got %v", floodErr)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("oversized worker took %s (possible stdout pipe deadlock)", elapsed)
	}

	// 4. External/untrusted worker returning not_modified=true without any request validator must fail closed.
	unsolicited304Worker := filepath.Join(t.TempDir(), "unsolicited-304-worker.sh")
	if err := os.WriteFile(unsolicited304Worker, []byte("#!/bin/sh\nprintf '{\"not_modified\":true}'\n"), 0o755); err != nil {
		t.Fatalf("write unsolicited-304 worker: %v", err)
	}
	if _, err := RunWorker(context.Background(), unsolicited304Worker, WorkerRequest{
		Source: m.Source,
		Shape:  "page",
	}); err == nil || !strings.Contains(err.Error(), "not_modified") {
		t.Fatalf("expected fail-closed error on unsolicited worker not_modified, got %v", err)
	}
}
