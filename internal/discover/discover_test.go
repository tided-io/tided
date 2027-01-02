package discover

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/manifest"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func mkResp(status int, ct, body string, hdrs map[string]string) *http.Response {
	h := make(http.Header)
	if ct != "" {
		h.Set("Content-Type", ct)
	}
	for k, v := range hdrs {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func newTestFetchClient(rt rtFunc) *fetch.Client {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	c := fetch.NewClient()
	c.HTTPClient = &http.Client{
		Transport: rt,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	c.MinInterval = time.Millisecond
	c.Now = func() time.Time { return now }
	c.Sleep = func(_ context.Context, d time.Duration) error {
		now = now.Add(d)
		return nil
	}
	return c
}

func TestDiscoverSurfaceThinSPAShellFeedSitemapAndEmitTOML(t *testing.T) {
	c := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host + r.URL.Path {
		case "portal.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\nSitemap: https://portal.invalid/sitemap_index.xml\n", nil), nil
		case "portal.invalid/sitemap_index.xml":
			return mkResp(200, "application/xml", `<sitemapindex><sitemap><loc>https://portal.invalid/sitemap-uscode.xml</loc></sitemap></sitemapindex>`, nil), nil
		case "portal.invalid/sitemap-uscode.xml":
			return mkResp(200, "application/xml", `<urlset><url><loc>https://portal.invalid/rss/uscode.xml</loc></url><url><loc>https://portal.invalid/download.html</loc></url></urlset>`, nil), nil
		case "portal.invalid/app/collection/USCODE":
			html := `<!doctype html><html><head><title>USCODE Portal</title>` +
				`<link rel="alternate" type="application/rss+xml" title="USCODE RSS" href="/rss/uscode.xml">` +
				`</head><body><div id="root"></div><script>fetch("/api/v1/collections/USCODE.json");</script></body></html>`
			return mkResp(200, "text/html", html, nil), nil
		case "portal.invalid/rss/uscode.xml":
			rss := `<?xml version="1.0"?><rss version="2.0"><channel><title>USCODE</title><item><title>Title 26</title></item></channel></rss>`
			return mkResp(200, "application/rss+xml", rss, map[string]string{
				"Last-Modified": "Sun, 14 Dec 2026 00:00:00 GMT",
			}), nil
		case "portal.invalid/llms.txt":
			return mkResp(200, "text/plain", "# Portal Index\n- /rss/uscode.xml\n", nil), nil
		default:
			return mkResp(404, "text/plain", "not found", nil), nil
		}
	})

	rep, err := ExecuteWithClient(context.Background(), c, Request{
		Mode:        ModeSurface,
		SeedURLs:    []string{"https://portal.invalid/app/collection/USCODE"},
		MaxPages:    15,
		MaxSitemaps: 5,
	})
	if err != nil {
		t.Fatalf("ExecuteWithClient surface: %v", err)
	}
	if !rep.Diagnosis.ThinSPAShell {
		t.Fatalf("expected ThinSPAShell=true, got %+v", rep.Diagnosis)
	}
	if rep.Diagnosis.StaticLinkCount != 0 {
		t.Fatalf("expected 0 static links on SPA shell, got %d", rep.Diagnosis.StaticLinkCount)
	}
	if len(rep.Robots.Sitemaps) != 2 {
		t.Fatalf("expected 2 expanded sitemaps, got %v", rep.Robots.Sitemaps)
	}
	if len(rep.Candidates) == 0 || rep.Candidates[0].URL != "https://portal.invalid/rss/uscode.xml" || rep.Candidates[0].RecommendedShape != "feed" {
		t.Fatalf("expected top candidate to be discovered RSS feed, got %+v", rep.Candidates)
	}
	if !rep.Candidates[0].LastModifiedSupported || rep.Candidates[0].ETagSupported || rep.Candidates[0].SHA256 == "" {
		t.Fatalf("unexpected feed candidate metadata: %+v", rep.Candidates[0])
	}
	if len(rep.APIHints) != 1 || rep.APIHints[0].URL != "https://portal.invalid/api/v1/collections/USCODE.json" || rep.APIHints[0].ByteEnd <= rep.APIHints[0].ByteStart {
		t.Fatalf("expected static JS api hint with byte span, got %+v", rep.APIHints)
	}
	if !containsString(rep.EscalationHints, "use_discovered_feed") || !containsString(rep.EscalationHints, "browser_xhr_optional") {
		t.Fatalf("expected feed + xhr escalation hints, got %v", rep.EscalationHints)
	}

	// EmitTOML must synthesize a valid manifest parseable by internal/manifest.
	tomlText := rep.EmitTOML("portal")
	tmpDir := t.TempDir()
	tomlPath := filepath.Join(tmpDir, "tided.toml")
	if err := os.WriteFile(tomlPath, []byte(tomlText), 0o644); err != nil {
		t.Fatalf("write emitted toml: %v", err)
	}
	parsed, err := manifest.Load(tomlPath)
	if err != nil {
		t.Fatalf("emitted tided.toml failed manifest.Load: %v\n%s", err, tomlText)
	}
	if parsed.Project.Name != "portal" || len(parsed.Modules) == 0 || parsed.Modules[0].Shape != "feed" {
		t.Fatalf("unexpected parsed emitted manifest: %+v", parsed)
	}

	// PolicyFeatureRow exports deterministic graphula/v1 features.
	row := rep.PolicyFeatureRow("portal")
	if row.Circumstances["thin_spa_shell"] != "true" {
		t.Fatalf("expected thin_spa_shell=true in feature row, got %+v", row.Circumstances)
	}
	if row.Params["feed_count"] == nil || *row.Params["feed_count"] != "1" || row.Params["js_api_hint_count"] == nil || *row.Params["js_api_hint_count"] != "1" {
		t.Fatalf("unexpected feature params: %+v", row.Params)
	}
}

func TestDiscoverRelocate404AndPermanentRedirect(t *testing.T) {
	c := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host + r.URL.Path {
		case "statute.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\nSitemap: https://statute.invalid/sitemap.xml\n", nil), nil
		case "statute.invalid/sitemap.xml":
			return mkResp(200, "application/xml", `<urlset><url><loc>https://statute.invalid/download.html</loc></url><url><loc>https://statute.invalid/about.html</loc></url></urlset>`, nil), nil
		case "statute.invalid/download/download.shtml":
			return mkResp(404, "text/html", "<html><body>404 Not Found</body></html>", nil), nil
		case "statute.invalid/download/":
			return mkResp(200, "text/html", `<html><body><a href="/download.html">Download Title 26 XML</a><a href="/about.html">About</a></body></html>`, nil), nil
		case "statute.invalid/":
			return mkResp(200, "text/html", `<html><body><a href="/download.html">Downloads</a></body></html>`, nil), nil
		case "statute.invalid/download.html":
			return mkResp(200, "text/html", `<html><body><h1>US Code Downloads</h1><a href="/xml_usc26.zip">Title 26</a></body></html>`, nil), nil
		case "statute.invalid/about.html":
			return mkResp(200, "text/html", `<html><body>About us</body></html>`, nil), nil
		case "statute.invalid/old-guide":
			return mkResp(301, "", "", map[string]string{"Location": "/new-guide"}), nil
		case "statute.invalid/new-guide":
			return mkResp(200, "text/html", `<html><body><h1>New Guide</h1></body></html>`, nil), nil
		default:
			return mkResp(404, "text/plain", "not found", nil), nil
		}
	})

	// 1. 404 relocation recovery ranks /download.html #1.
	rep404, err := ExecuteWithClient(context.Background(), c, Request{
		Mode:        ModeRelocate,
		SeedURLs:    []string{"https://statute.invalid/download/download.shtml"},
		MaxPages:    15,
		MaxSitemaps: 3,
	})
	if err != nil {
		t.Fatalf("relocate 404: %v", err)
	}
	if rep404.Diagnosis.InitialStatus != 404 {
		t.Fatalf("expected status 404, got %d", rep404.Diagnosis.InitialStatus)
	}
	if len(rep404.RelocationCandidates) == 0 || rep404.RelocationCandidates[0].CandidateURL != "https://statute.invalid/download.html" {
		t.Fatalf("expected /download.html as top relocation candidate, got %+v", rep404.RelocationCandidates)
	}
	top := rep404.RelocationCandidates[0]
	if top.Status != 200 || top.EvidenceSHA256 == "" || !containsString(top.MatchSignals, "basename_stem_match") {
		t.Fatalf("unexpected top relocation candidate details: %+v", top)
	}

	// Unobserved HTML metrics on a 404 must export as JSON null (nil), never "0".
	row := rep404.PolicyFeatureRow("statute")
	if row.Params["http_status"] == nil || *row.Params["http_status"] != "404" {
		t.Fatalf("expected http_status=404, got %+v", row.Params)
	}
	if row.Params["js_api_hint_count"] != nil || row.Params["visible_text_bytes"] != nil {
		t.Fatalf("expected nil (JSON null) for unobserved HTML features on 404, got %+v", row.Params)
	}
	rawRow, _ := row.MarshalCompact()
	if !strings.Contains(string(rawRow), `"js_api_hint_count":null`) {
		t.Fatalf("expected explicit JSON null in serialized row: %s", string(rawRow))
	}

	// 2. Permanent 301 redirect produces score=100 redirect_permanent relocation candidate.
	rep301, err := ExecuteWithClient(context.Background(), c, Request{
		Mode:     ModeRelocate,
		SeedURLs: []string{"https://statute.invalid/old-guide"},
		MaxPages: 5,
	})
	if err != nil {
		t.Fatalf("relocate 301: %v", err)
	}
	if len(rep301.RelocationCandidates) == 0 || rep301.RelocationCandidates[0].CandidateURL != "https://statute.invalid/new-guide" || rep301.RelocationCandidates[0].Score != 100 {
		t.Fatalf("expected score=100 redirect_permanent candidate, got %+v", rep301.RelocationCandidates)
	}
}

func TestDiscoverDigGoalDirectedPriorityRobotsCapsAndArtifacts(t *testing.T) {
	hits := map[string]int{}
	c := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
		hits[r.URL.Host+r.URL.Path]++
		switch r.URL.Host + r.URL.Path {
		case "dig.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nDisallow: /private/\n", nil), nil
		case "dig.invalid/index.html":
			html := `<!doctype html><html><head><title>Archive</title></head><body>` +
				`<nav><a href="/noise-1.html">Noise 1</a><a href="/noise-2.html">Noise 2</a></nav>` +
				`<main><table><tr><td><a href="/releases/title-26.html">Title 26 Releases</a></td></tr></table>` +
				`<a rel="next" href="/page2.html">Next Page</a>` +
				`<a href="/private/secret-release.html">Secret Release</a>` +
				`<a href="https://evil.invalid/release.html">External Release</a>` +
				`</main></body></html>`
			return mkResp(200, "text/html", html, nil), nil
		case "dig.invalid/page2.html":
			html := `<!doctype html><html><head><title>Archive Page 2</title></head><body>` +
				`<main><a href="/releases/2026-release.html">2026 Release</a>` +
				`<a href="/files/xml_usc26.zip">Title 26 ZIP</a></main></body></html>`
			return mkResp(200, "text/html", html, nil), nil
		case "dig.invalid/releases/title-26.html":
			html := `<!doctype html><html><head><title>Title 26</title></head><body>` +
				`<main><p>Current release details for Title 26 statutory archive.</p>` +
				`<a href="/releases/deep-level2.html">Deep Level 2 Release</a></main>` +
				`<script>const endpoint = "/api/v2/releases.json";</script></body></html>`
			return mkResp(200, "text/html", html, nil), nil
		default:
			return mkResp(200, "text/html", `<html><body><p>Other</p></body></html>`, nil), nil
		}
	})

	rep, err := ExecuteWithClient(context.Background(), c, Request{
		Mode:        ModeDig,
		SeedURLs:    []string{"https://dig.invalid/index.html"},
		MaxDepth:    2,
		MaxPages:    3,
		MaxSitemaps: 0,
		Match:       "release|title-26",
	})
	if err != nil {
		t.Fatalf("ExecuteWithClient dig: %v", err)
	}
	if hits["dig.invalid/private/secret-release.html"] != 0 {
		t.Fatalf("robots-disallowed /private/ path was fetched %d times", hits["dig.invalid/private/secret-release.html"])
	}
	if hits["evil.invalid/release.html"] != 0 {
		t.Fatalf("unlisted off-host URL was fetched %d times", hits["evil.invalid/release.html"])
	}
	if hits["dig.invalid/noise-1.html"] != 0 || hits["dig.invalid/noise-2.html"] != 0 {
		t.Fatalf("boilerplate nav noise links were fetched during focused dig: %+v", hits)
	}
	if hits["dig.invalid/files/xml_usc26.zip"] != 0 {
		t.Fatalf("linked .zip artifact should be recorded without fetching binary body")
	}
	if len(rep.Nodes) != 3 {
		t.Fatalf("expected exactly 3 nodes under MaxPages=3, got %d: %+v", len(rep.Nodes), rep.Nodes)
	}
	if !containsString(rep.LimitsHit, "max_pages") || !containsString(rep.LimitsHit, "off_host_skipped") {
		t.Fatalf("expected max_pages and off_host_skipped in LimitsHit, got %v", rep.LimitsHit)
	}
	foundZIP := false
	for _, cand := range rep.Candidates {
		if cand.URL == "https://dig.invalid/files/xml_usc26.zip" && cand.Kind == "raw_artifact" && cand.RecommendedShape == "raw" {
			foundZIP = true
		}
	}
	if !foundZIP {
		t.Fatalf("expected linked .zip artifact candidate, got %+v", rep.Candidates)
	}
	if len(rep.APIHints) != 1 || rep.APIHints[0].URL != "https://dig.invalid/api/v2/releases.json" {
		t.Fatalf("expected static JS api hint from descended page, got %+v", rep.APIHints)
	}
}

func TestDiscoverWorkerIsolationExternalDriverAndValidation(t *testing.T) {
	// 1. Validation fail-closed checks.
	if _, err := (Request{Mode: "bogus", SeedURLs: []string{"https://a.invalid"}}).NormalizeAndValidate(); err == nil {
		t.Fatal("expected invalid mode error")
	}
	if _, err := (Request{Mode: ModeDig, SeedURLs: []string{"https://a.invalid"}, MaxDepth: 99}).NormalizeAndValidate(); err == nil {
		t.Fatal("expected max_depth ceiling error")
	}
	if _, err := (Request{Mode: ModeDig, SeedURLs: []string{"https://a.invalid"}, MaxPages: 500}).NormalizeAndValidate(); err == nil {
		t.Fatal("expected max_pages ceiling error")
	}
	if _, err := (Request{Mode: ModeSurface, SeedURLs: []string{"https://user:pass@a.invalid"}}).NormalizeAndValidate(); err == nil {
		t.Fatal("expected embedded credentials rejection")
	}
	if _, err := (Request{Mode: ModeSurface, SeedURLs: []string{"https://a.invalid"}, Driver: "../evil/bin"}).NormalizeAndValidate(); err == nil {
		t.Fatal("expected invalid driver slug rejection")
	}

	// 2. Missing external driver fails closed.
	if _, err := RunWorker(context.Background(), "", Request{
		Mode:     ModeSurface,
		SeedURLs: []string{"https://a.invalid"},
		Driver:   "missing-discover-driver",
	}); err == nil || !strings.Contains(err.Error(), "driver missing-discover-driver not installed") {
		t.Fatalf("expected fail-closed missing driver error, got %v", err)
	}

	// 2b. Built-in chrome driver fails closed with errored: no browser across dig mode when absent.
	t.Setenv("TIDED_BROWSER", "none")
	c := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
		return mkResp(404, "text/plain", "", nil), nil
	})
	repChrome, err := ExecuteWithClient(context.Background(), c, Request{
		Mode:     ModeDig,
		SeedURLs: []string{"https://a.invalid/app"},
		Driver:   "chrome",
	})
	if err != nil {
		t.Fatalf("ExecuteWithClient chrome unexpected top-level err: %v", err)
	}
	if repChrome.Error != "errored: no browser" {
		t.Fatalf("expected chrome dig mode to fail closed with errored: no browser, got %+v", repChrome)
	}

	if runtime.GOOS == "windows" {
		return
	}

	// 3. Executable external discovery driver runs with stripped env ($TIDED_HOME/$HOME absent) and empty workdir.
	t.Setenv("TIDED_HOME", t.TempDir())
	drv := filepath.Join(t.TempDir(), "fake-discover-driver.sh")
	script := `#!/bin/sh
if [ -n "${TIDED_HOME:-}" ] || [ -n "${HOME:-}" ]; then
  echo "LEAKED_ENV" >&2
  exit 99
fi
if [ -n "$(ls -A .)" ]; then
  echo "NON_EMPTY_WORKDIR" >&2
  exit 98
fi
cat >/dev/null
printf '{"schema":"tided.discovery/v1","mode":"surface","seed_urls":["https://a.invalid/"],"driver":"custom-disc","robots":{"origin":"https://a.invalid","allowed":true,"crawl_delay_ms":0,"sitemaps":[]},"diagnosis":{"initial_status":200},"candidates":[],"relocation_candidates":[],"api_hints":[],"escalation_hints":[],"nodes":[],"edges":[],"limits_hit":[]}\n'
`
	if err := os.WriteFile(drv, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake driver: %v", err)
	}
	t.Setenv("TIDED_DRIVER_CUSTOM_DISC", drv)
	// DR-011: the keeper prechecks robots.txt for every seed before an external discovery driver
	// starts. Answer in process here; internal/fetch tests cover the gate itself.
	prechecked := 0
	allowSeeds := true
	fetch.StubPrecheck(t, func(_ context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		prechecked++
		if !allowSeeds {
			return fetch.WorkerResponse{Robots: &fetch.RobotsVerdict{Origin: req.Source, Allowed: false, Outcome: fetch.RobotsOutcomeExplicitDisallow}}, nil
		}
		return fetch.WorkerResponse{Robots: &fetch.RobotsVerdict{Origin: req.Source, Allowed: true, Outcome: fetch.RobotsOutcomeExplicitAllow}}, nil
	})
	rep, err := RunWorker(context.Background(), "", Request{
		Mode:     ModeSurface,
		SeedURLs: []string{"https://a.invalid/"},
		Driver:   "custom-disc",
	})
	if err != nil {
		t.Fatalf("external discovery driver failed: %v", err)
	}
	if rep.Schema != SchemaVersion || rep.Driver != "custom-disc" || rep.Diagnosis.InitialStatus != 200 {
		t.Fatalf("unexpected external discovery report: %+v", rep)
	}
	if prechecked != 1 {
		t.Fatalf("external discovery driver prechecks = %d, want 1 per seed", prechecked)
	}
	allowSeeds = false
	if _, err := RunWorker(context.Background(), "", Request{
		Mode:     ModeSurface,
		SeedURLs: []string{"https://a.invalid/"},
		Driver:   "custom-disc",
	}); err == nil || !strings.Contains(err.Error(), "disallowed by robots.txt") {
		t.Fatalf("external discovery driver on a disallowed seed: err = %v", err)
	}

	// Verify canonical JSON marshaling succeeds cleanly.
	b, err := rep.MarshalCanonical()
	if err != nil {
		t.Fatalf("MarshalCanonical: %v", err)
	}
	var roundTrip Report
	if err := json.Unmarshal(b, &roundTrip); err != nil || roundTrip.Schema != SchemaVersion {
		t.Fatalf("canonical JSON round-trip failed: err=%v rep=%+v", err, roundTrip)
	}
}

func TestDiscoverRealWorldSitemapRelevanceSPAFeedProbeAnd404BodyRelocation(t *testing.T) {
	c := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host + r.URL.Path {
		// 1. Portal with many sitemaps + thin SPA shell with NO <link rel="alternate"> (conventional /rss/<slug>.xml).
		case "govportal.invalid/robots.txt":
			return mkResp(200, "text/plain",
				"User-agent: *\nAllow: /\n"+
					"Sitemap: https://govportal.invalid/sitemap/ALPHA_sitemap_index.xml\n"+
					"Sitemap: https://govportal.invalid/sitemap/BETA_sitemap_index.xml\n"+
					"Sitemap: https://govportal.invalid/sitemap/USCODE_sitemap_index.xml\n", nil), nil
		case "govportal.invalid/sitemap/USCODE_sitemap_index.xml":
			return mkResp(200, "application/xml", `<urlset><url><loc>https://govportal.invalid/uscode/2026</loc></url></urlset>`, nil), nil
		case "govportal.invalid/sitemap/ALPHA_sitemap_index.xml":
			return mkResp(200, "application/xml", `<urlset><url><loc>https://govportal.invalid/alpha/1</loc></url></urlset>`, nil), nil
		case "govportal.invalid/app/collection/USCODE":
			return mkResp(200, "text/html", `<!doctype html><html><head><title>USCODE</title></head><body><div id="root"></div><script src="/bundle.js"></script></body></html>`, nil), nil
		case "govportal.invalid/rss/uscode.xml":
			return mkResp(200, "application/rss+xml", `<?xml version="1.0"?><rss version="2.0"><channel><title>USCODE</title></channel></rss>`, map[string]string{
				"Last-Modified": "Wed, 16 Dec 2026 00:00:00 GMT",
			}), nil

		// 2. Legacy 404 whose parent dir returns 403 and root is a meta-refresh shim, while 404 body itself links /download.html.
		case "house.invalid/robots.txt":
			return mkResp(404, "text/plain", "", nil), nil
		case "house.invalid/download/download.shtml":
			return mkResp(404, "text/html", `<!doctype html><html><body><nav><a href="/download.html">Download US Code</a></nav><p>Not found</p></body></html>`, nil), nil
		case "house.invalid/download/":
			return mkResp(403, "text/html", "<html><body>Forbidden</body></html>", nil), nil
		case "house.invalid/":
			return mkResp(200, "text/html", `<html><head><meta http-equiv="refresh" content="0; url=browse.html"></head><body>moved</body></html>`, nil), nil
		case "house.invalid/browse.html":
			return mkResp(200, "text/html", `<html><body><a href="/download.html">Downloads</a></body></html>`, nil), nil
		case "house.invalid/download.html":
			return mkResp(200, "text/html", `<html><body><h1>US Code Downloads</h1></body></html>`, nil), nil
		default:
			return mkResp(404, "text/plain", "not found", nil), nil
		}
	})

	// 1. With MaxSitemaps=1, seed-relevant USCODE_sitemap_index.xml MUST beat alphabetical ALPHA_sitemap_index.xml,
	// and thin SPA shell without <link rel="alternate"> must probe conventional /rss/uscode.xml.
	repSPA, err := ExecuteWithClient(context.Background(), c, Request{
		Mode:        ModeSurface,
		SeedURLs:    []string{"https://govportal.invalid/app/collection/USCODE"},
		MaxPages:    12,
		MaxSitemaps: 1,
	})
	if err != nil {
		t.Fatalf("surface SPA real-world pattern: %v", err)
	}
	foundUSCodeSM := false
	for _, cand := range repSPA.Candidates {
		if cand.URL == "https://govportal.invalid/sitemap/USCODE_sitemap_index.xml" && cand.Kind == "sitemap" {
			foundUSCodeSM = true
		}
	}
	if !foundUSCodeSM {
		t.Fatalf("expected seed-relevant USCODE sitemap to be prioritized over alphabetical ALPHA under MaxSitemaps=1, got %+v", repSPA.Candidates)
	}
	if len(repSPA.Candidates) == 0 || repSPA.Candidates[0].URL != "https://govportal.invalid/rss/uscode.xml" || repSPA.Candidates[0].RecommendedShape != "feed" {
		t.Fatalf("expected conventional /rss/uscode.xml feed discovery on thin SPA shell, got %+v", repSPA.Candidates)
	}

	// 2. 404 relocation recovers /download.html even when /download/ is 403 and / is a meta-refresh shim.
	rep404, err := ExecuteWithClient(context.Background(), c, Request{
		Mode:        ModeRelocate,
		SeedURLs:    []string{"https://house.invalid/download/download.shtml"},
		MaxPages:    10,
		MaxSitemaps: 1,
	})
	if err != nil {
		t.Fatalf("relocate 404 real-world pattern: %v", err)
	}
	if len(rep404.RelocationCandidates) == 0 || rep404.RelocationCandidates[0].CandidateURL != "https://house.invalid/download.html" {
		t.Fatalf("expected /download.html relocation recovered from 404 page & meta-refresh parent, got %+v", rep404.RelocationCandidates)
	}
}

func TestDiscoverMultiSeedSurfaceAcrossOrigins(t *testing.T) {
	c := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host + r.URL.Path {
		case "alpha.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\n", nil), nil
		case "alpha.invalid/docs":
			html := `<!doctype html><html><head><title>Alpha Docs</title>` +
				`<link rel="alternate" type="application/rss+xml" title="Alpha Feed" href="/feed.xml">` +
				`</head><body><main><p>Alpha documentation content.</p></main></body></html>`
			return mkResp(200, "text/html", html, nil), nil
		case "alpha.invalid/feed.xml":
			return mkResp(200, "application/rss+xml", `<?xml version="1.0"?><rss><channel><title>Alpha</title><item><title>v1</title></item></channel></rss>`, nil), nil
		case "beta.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\n", nil), nil
		case "beta.invalid/releases":
			html := `<!doctype html><html><head><title>Beta Releases</title></head><body><main>` +
				`<a href="/r1">R1</a><a href="/r2">R2</a><a href="/r3">R3</a><a href="/r4">R4</a><a href="/r5">R5</a>` +
				`</main></body></html>`
			return mkResp(200, "text/html", html, nil), nil
		default:
			return mkResp(404, "text/plain", "not found", nil), nil
		}
	})

	rep, err := ExecuteWithClient(context.Background(), c, Request{
		Mode:        ModeSurface,
		SeedURLs:    []string{"https://alpha.invalid/docs", "https://beta.invalid/releases"},
		MaxPages:    20,
		MaxSitemaps: 2,
	})
	if err != nil {
		t.Fatalf("ExecuteWithClient multi-seed: %v", err)
	}
	var foundAlphaFeed, foundBetaLinks bool
	for _, cand := range rep.Candidates {
		if cand.URL == "https://alpha.invalid/feed.xml" && cand.RecommendedShape == "feed" {
			foundAlphaFeed = true
		}
		if cand.URL == "https://beta.invalid/releases" && cand.RecommendedShape == "links" {
			foundBetaLinks = true
		}
	}
	if !foundAlphaFeed || !foundBetaLinks {
		t.Fatalf("expected candidates from BOTH origins (alphaFeed=%v betaLinks=%v), got %+v", foundAlphaFeed, foundBetaLinks, rep.Candidates)
	}
}

func TestDiscoverProbeAtomicAndRobotsOutcomes(t *testing.T) {
	hits := map[string]int{}
	c := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
		key := r.URL.Host + r.URL.Path
		hits[key]++
		switch key {
		case "atomic.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\nSitemap: https://atomic.invalid/sitemap.xml\n", nil), nil
		case "atomic.invalid/app/USCODE":
			html := `<!doctype html><html><head><link rel="alternate" type="application/rss+xml" href="/rss/uscode.xml"></head><body><div id="root"></div><script>fetch("/api/v1/items.json");</script></body></html>`
			return mkResp(200, "text/html", html, nil), nil
		case "waf.invalid/robots.txt":
			return mkResp(200, "text/html", `<!doctype html><html><body>Just a moment...</body></html>`, nil), nil
		case "waf.invalid/page":
			return mkResp(200, "text/html", `<!doctype html><html><body><main><p>hello</p></main></body></html>`, nil), nil
		case "blocked.invalid/robots.txt":
			return mkResp(403, "text/html", `<html><body>403 Forbidden</body></html>`, nil), nil
		case "disallow.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nDisallow: /\n", nil), nil
		default:
			return mkResp(404, "text/plain", "not found", nil), nil
		}
	})

	// 1. Atomic probe MUST NOT fetch sitemap.xml or /rss/uscode.xml (strictly 1 robots + 1 seed GET).
	rep, err := ExecuteWithClient(context.Background(), c, Request{
		Mode:     ModeProbe,
		SeedURLs: []string{"https://atomic.invalid/app/USCODE"},
	})
	if err != nil {
		t.Fatalf("probe atomic: %v", err)
	}
	if hits["atomic.invalid/sitemap.xml"] != 0 || hits["atomic.invalid/rss/uscode.xml"] != 0 {
		t.Fatalf("atomic probe performed extra fetches: %+v", hits)
	}
	if rep.Robots.Outcome != fetch.RobotsOutcomeExplicitAllow || rep.Robots.Status != 200 {
		t.Fatalf("unexpected robots telemetry: %+v", rep.Robots)
	}
	if len(rep.Robots.Sitemaps) != 1 || len(rep.Candidates) != 1 || rep.Candidates[0].DiscoveredVia != "link_alternate_declared" {
		t.Fatalf("expected declared sitemap + declared feed without fetching them, got robots=%+v cands=%+v", rep.Robots, rep.Candidates)
	}

	// 2. HTML WAF challenge returned on /robots.txt classifies as html_non_robots (never explicit_allow).
	repWAF, err := ExecuteWithClient(context.Background(), c, Request{
		Mode:     ModeProbe,
		SeedURLs: []string{"https://waf.invalid/page"},
	})
	if err != nil {
		t.Fatalf("probe waf: %v", err)
	}
	if repWAF.Robots.Outcome != fetch.RobotsOutcomeHTMLNonRobots || !containsString(repWAF.EscalationHints, "robots_html_challenge") {
		t.Fatalf("expected html_non_robots + robots_html_challenge, got robots=%+v hints=%v", repWAF.Robots, repWAF.EscalationHints)
	}
	wafFeat := repWAF.PolicyFeatureRow("")
	if wafFeat.Circumstances["robots_outcome"] != fetch.RobotsOutcomeHTMLNonRobots {
		t.Fatalf("expected robots_outcome=html_non_robots in feature row, got %+v", wafFeat.Circumstances)
	}

	// 3. HTTP 403 on /robots.txt classifies as http_error with robots_status="403" and http_status=nil.
	rep403, err := ExecuteWithClient(context.Background(), c, Request{
		Mode:     ModeProbe,
		SeedURLs: []string{"https://blocked.invalid/page"},
	})
	if err != nil {
		t.Fatalf("probe 403: %v", err)
	}
	if rep403.Robots.Outcome != fetch.RobotsOutcomeHTTPError || rep403.Robots.Status != 403 || hits["blocked.invalid/page"] != 0 {
		t.Fatalf("expected http_error 403 with zero target fetch, got robots=%+v hits=%+v", rep403.Robots, hits)
	}
	feat403 := rep403.PolicyFeatureRow("")
	if feat403.Params["robots_status"] == nil || *feat403.Params["robots_status"] != "403" || feat403.Params["http_status"] != nil {
		t.Fatalf("expected robots_status=403 and http_status=null, got %+v", feat403.Params)
	}

	// 4. Explicit Disallow classifies as explicit_disallow (distinct from http_error).
	repDis, err := ExecuteWithClient(context.Background(), c, Request{
		Mode:     ModeProbe,
		SeedURLs: []string{"https://disallow.invalid/page"},
	})
	if err != nil {
		t.Fatalf("probe disallow: %v", err)
	}
	if repDis.Robots.Outcome != fetch.RobotsOutcomeExplicitDisallow || repDis.Robots.Allowed {
		t.Fatalf("expected explicit_disallow, got %+v", repDis.Robots)
	}
}

func TestWordPressOEmbedExclusionFeedRankingAndYoastSitemaps(t *testing.T) {
	hits := map[string]int{}
	c := newTestFetchClient(func(req *http.Request) (*http.Response, error) {
		k := req.URL.Host + req.URL.Path
		hits[k]++
		switch k {
		case "wp.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\nSitemap: https://wp.invalid/sitemap_index.xml\n", nil), nil
		case "wp.invalid/sitemap_index.xml":
			// Non-vacuous <lastmod> check: post-sitemap2.xml (14:00-05:00 == 19:00Z) is newer than
			// post-sitemap.xml (17:00Z) despite sorting alphabetically AFTER it, and "unknown" garbage
			// must never outrank parsed ISO dates.
			return mkResp(200, "application/xml", `<sitemapindex>
  <sitemap><loc>https://wp.invalid/author-sitemap.xml</loc><lastmod>2026-12-19T00:00:00Z</lastmod></sitemap>
  <sitemap><loc>https://wp.invalid/post-sitemap.xml</loc><lastmod>2026-12-18T17:00:00Z</lastmod></sitemap>
  <sitemap><loc>https://wp.invalid/post-sitemap2.xml</loc><lastmod>2026-12-18T14:00:00-05:00</lastmod></sitemap>
  <sitemap><loc>https://wp.invalid/post-sitemap3.xml</loc><lastmod>unknown</lastmod></sitemap>
</sitemapindex>`, nil), nil
		case "wp.invalid/post-sitemap2.xml":
			return mkResp(200, "application/xml", `<urlset><url><loc>https://wp.invalid/2026/latest</loc></url></urlset>`, nil), nil
		case "wp.invalid/post-sitemap.xml":
			return mkResp(200, "application/xml", `<urlset><url><loc>https://wp.invalid/2026/older</loc></url></urlset>`, nil), nil
		case "wp.invalid/":
			html := `<!doctype html><html><head>
<title>WP News</title>
<link rel="alternate" type="application/rss+xml" title="WP News &raquo; Comments Feed" href="/comments/feed/" />
<link rel="alternate" type="application/rss+xml" title="WP News &raquo; Feed" href="/feed/" />
<link rel="alternate" type="application/json" title="WP JSON Feed" href="/feed.json" />
<link rel="alternate" type="application/rdf+xml" title="WP RDF Feed" href="/rdf.xml" />
<link rel="alternate" type="application/rss+xml" title="Broken HTML Feed" href="/broken-feed" />
<link rel="alternate" type="application/xhtml+xml" title="XHTML Feed Page" href="/feed-page" />
<link rel="alternate" type="application/json+oembed" href="/wp-json/oembed/1.0/embed?url=https%3A%2F%2Fwp.invalid%2F" />
<link rel="alternate" type="text/xml+oembed" href="/wp-json/oembed/1.0/embed?url=https%3A%2F%2Fwp.invalid%2F&amp;format=xml" />
<link rel="alternate" type="application/json" href="/wp-json/wp/v2/pages/1" />
</head><body><main><p>Real editorial news content for WP News.</p></main></body></html>`
			return mkResp(200, "text/html", html, nil), nil
		case "wp.invalid/feed/":
			return mkResp(200, "application/rss+xml", `<rss version="2.0"><channel><title>Main</title></channel></rss>`, nil), nil
		case "wp.invalid/comments/feed/":
			return mkResp(200, "application/rss+xml", `<rss version="2.0"><channel><title>Comments</title></channel></rss>`, nil), nil
		case "wp.invalid/feed.json":
			return mkResp(200, "application/json", `{"version":"https://jsonfeed.org/version/1.1","title":"WP JSON Feed","items":[]}`, nil), nil
		case "wp.invalid/rdf.xml":
			return mkResp(200, "application/rdf+xml", `<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns="http://purl.org/rss/1.0/"><channel><title>RDF</title></channel></rdf:RDF>`, nil), nil
		case "wp.invalid/broken-feed":
			return mkResp(200, "text/html", `<html><body>not actually a feed</body></html>`, nil), nil
		default:
			return mkResp(404, "text/plain", "not found", nil), nil
		}
	})

	// 1. WordPress site: oEmbed/wp-json/xhtml/HTML-masquerade excluded; /feed/ + /feed.json + /rdf.xml kept;
	// /feed/ ranks #1 ahead of /comments/feed/; freshest UTC post-sitemap2.xml beats post-sitemap.xml,
	// post-sitemap3.xml ("unknown"), and author-sitemap.xml under MaxSitemaps=2.
	rep, err := ExecuteWithClient(context.Background(), c, Request{
		Mode:        ModeSurface,
		SeedURLs:    []string{"https://wp.invalid/"},
		MaxSitemaps: 2,
	})
	if err != nil {
		t.Fatalf("surface wp.invalid: %v", err)
	}
	var feeds []string
	feedSet := map[string]bool{}
	for _, cand := range rep.Candidates {
		if strings.Contains(cand.URL, "oembed") || strings.Contains(cand.URL, "/wp-json/wp/v2/") ||
			strings.HasSuffix(cand.URL, "/broken-feed") || strings.HasSuffix(cand.URL, "/feed-page") {
			t.Fatalf("non-feed URL leaked as candidate: %+v", cand)
		}
		if cand.Kind == "feed" {
			feeds = append(feeds, cand.URL)
			feedSet[cand.URL] = true
		}
	}
	if len(feeds) != 4 {
		t.Fatalf("expected 4 valid feeds (/feed.json, /feed/, /rdf.xml, /comments/feed/), got %v", feeds)
	}
	// Primary site feeds (/feed/, /feed.json) must rank ahead of general (/rdf.xml) and comment (/comments/feed/) feeds.
	if !(feeds[0] == "https://wp.invalid/feed.json" && feeds[1] == "https://wp.invalid/feed/") &&
		!(feeds[0] == "https://wp.invalid/feed/" && feeds[1] == "https://wp.invalid/feed.json") {
		t.Fatalf("expected primary site feeds (/feed/, /feed.json) in top 2, got feeds=%v", feeds)
	}
	if feeds[2] != "https://wp.invalid/rdf.xml" || feeds[3] != "https://wp.invalid/comments/feed/" {
		t.Fatalf("expected /rdf.xml ranked ahead of /comments/feed/, got feeds=%v", feeds)
	}
	if !feedSet["https://wp.invalid/feed.json"] || !feedSet["https://wp.invalid/rdf.xml"] {
		t.Fatalf("expected JSON Feed (application/json) and RSS 1.0 RDF accepted, got feeds=%v", feeds)
	}
	if hits["wp.invalid/post-sitemap2.xml"] != 1 || hits["wp.invalid/post-sitemap.xml"] != 0 ||
		hits["wp.invalid/post-sitemap3.xml"] != 0 || hits["wp.invalid/author-sitemap.xml"] != 0 {
		t.Fatalf("expected UTC-freshest post-sitemap2.xml prioritized, got hits=%v", hits)
	}
	if len(rep.Robots.Sitemaps) != 5 {
		t.Fatalf("expected all 5 sitemaps recorded in inventory, got %v", rep.Robots.Sitemaps)
	}

	// Verify namespaced <atom:feed> detection directly.
	if !isFeedContent("application/xml", []byte(`<?xml version="1.0"?><atom:feed xmlns:atom="http://www.w3.org/2005/Atom"></atom:feed>`)) {
		t.Fatal("expected namespaced <atom:feed> accepted by isFeedContent")
	}

	// 2. Crawl-delay: 12s origin in ModeSurface must NOT expire reqCtx during the 12s sleep,
	// caps child sitemap fetches to 1 (index only), and skips comment-feed probe.
	cDelay := newTestFetchClient(func(req *http.Request) (*http.Response, error) {
		k := req.URL.Host + req.URL.Path
		hits[k]++
		switch k {
		case "delay.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nCrawl-delay: 12\nAllow: /\nSitemap: https://delay.invalid/sitemap_index.xml\n", nil), nil
		case "delay.invalid/sitemap_index.xml":
			return mkResp(200, "application/xml", `<sitemapindex>
  <sitemap><loc>https://delay.invalid/post-sitemap.xml</loc><lastmod>2026-12-18T00:00:00Z</lastmod></sitemap>
  <sitemap><loc>https://delay.invalid/post-sitemap2.xml</loc><lastmod>2024-04-21T00:00:00Z</lastmod></sitemap>
</sitemapindex>`, nil), nil
		case "delay.invalid/":
			html := `<!doctype html><html><head>
<link rel="alternate" type="application/rss+xml" title="Delay Comments Feed" href="/comments/feed/" />
<link rel="alternate" type="application/rss+xml" title="Delay Feed" href="/feed/" />
</head><body><main><p>Delay site content with enough body text.</p></main></body></html>`
			return mkResp(200, "text/html", html, nil), nil
		case "delay.invalid/feed/":
			return mkResp(200, "application/rss+xml", `<rss version="2.0"><channel><title>Delay</title></channel></rss>`, nil), nil
		default:
			return mkResp(404, "text/plain", "not found", nil), nil
		}
	})
	// Enforce realistic context-deadline check against Crawl-delay sleep (fails if reqCtx < 12s!).
	cDelay.Sleep = func(ctx context.Context, d time.Duration) error {
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < d {
			return context.DeadlineExceeded
		}
		return nil
	}
	repDelay, err := ExecuteWithClient(context.Background(), cDelay, Request{
		Mode:        ModeSurface,
		SeedURLs:    []string{"https://delay.invalid/"},
		MaxSitemaps: 10,
		TimeoutMS:   60000,
	})
	if err != nil {
		t.Fatalf("surface delay.invalid: %v", err)
	}
	if hits["delay.invalid/sitemap_index.xml"] != 1 {
		t.Fatalf("sitemap_index.xml was killed by reqCtx during 12s Crawl-delay sleep: hits=%v", hits)
	}
	if hits["delay.invalid/post-sitemap.xml"] != 0 || hits["delay.invalid/comments/feed/"] != 0 {
		t.Fatalf("expected high Crawl-delay surface to cap child sitemaps and skip comment feed, hits=%v", hits)
	}
	if hits["delay.invalid/llms.txt"] != 0 || hits["delay.invalid/openapi.json"] != 0 || hits["delay.invalid/.well-known/security.txt"] != 0 {
		t.Fatalf("expected speculative well-known probes skipped under high Crawl-delay, hits=%v", hits)
	}
	if !containsString(repDelay.LimitsHit, "sitemap_crawl_delay_capped") {
		t.Fatalf("expected sitemap_crawl_delay_capped in LimitsHit, got %v", repDelay.LimitsHit)
	}
	if len(repDelay.Robots.Sitemaps) != 3 {
		t.Fatalf("expected child sitemaps recorded in inventory even when capped, got %v", repDelay.Robots.Sitemaps)
	}
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(data); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func mkBytesResp(status int, ct string, body []byte, hdrs map[string]string) *http.Response {
	h := make(http.Header)
	if ct != "" {
		h.Set("Content-Type", ct)
	}
	for k, v := range hdrs {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func TestDiscoverSitemapEcosystemsGzipGoogleNewsLocalesAndText(t *testing.T) {
	// 1. Unit checks for CMS sitemapKindRank tiers (Ghost, Shopify, Wix, SEOPress, AIOSEO, Google News, .gz).
	tierCases := []struct {
		url  string
		want int
	}{
		{"https://site.invalid/news-sitemap.xml", 0},
		{"https://site.invalid/monthly-news-sitemap.xml", 0},
		{"https://site.invalid/sitemap-news.xml.gz", 0},
		{"https://site.invalid/sitemap.rss", 0},
		{"https://site.invalid/sitemap-posts.xml", 1},          // Ghost
		{"https://site.invalid/sitemap-pages.xml", 1},          // Ghost
		{"https://site.invalid/sitemap_blogs_1.xml", 1},        // Shopify
		{"https://site.invalid/sitemap_products_1.xml", 1},     // Shopify
		{"https://site.invalid/sitemap_pages_1.xml", 1},        // Shopify
		{"https://site.invalid/blog-posts-sitemap.xml", 1},     // Wix
		{"https://site.invalid/pages-sitemap.xml", 1},          // Wix
		{"https://site.invalid/event-pages-sitemap.xml", 1},    // Wix
		{"https://site.invalid/sitemaps.xml", 1},               // SEOPress
		{"https://site.invalid/sitemaps/post-sitemap1.xml", 1}, // SEOPress
		{"https://site.invalid/sitemap.txt.gz", 1},             // Sitemaps.org text
		{"https://site.invalid/sitemap-0.xml", 2},              // Astro/Next.js generic chunk
		{"https://site.invalid/sitemap-tags.xml", 3},           // Ghost taxonomy
		{"https://site.invalid/sitemap-authors.xml", 3},        // Ghost taxonomy
		{"https://site.invalid/sitemap_collections_1.xml", 3},  // Shopify collection
		{"https://site.invalid/blog-categories-sitemap.xml", 3},
		{"https://site.invalid/video-news-sitemap.xml", 3}, // video demoted despite "news"
		{"https://site.invalid/sitemap-news-video.xml", 3},
		{"https://site.invalid/news-sitemap-video.xml", 3},
		{"https://site.invalid/author-sitemap.xml.gz", 3},
	}
	for _, tc := range tierCases {
		if got := sitemapKindRank(tc.url); got != tc.want {
			t.Fatalf("sitemapKindRank(%q) = %d, want %d", tc.url, got, tc.want)
		}
	}

	// 2. Gzipped sitemap index + gzipped Google News sitemap + >8 MiB zip bomb + Astro empty xmlns:news guard.
	newsIndexGZ := gzipBytes(t, []byte(`<?xml version="1.0" encoding="UTF-8"?>
<sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <sitemap><loc>https://news.invalid/news-sitemap.xml.gz</loc><lastmod>2026-12-20T14:00:00Z</lastmod></sitemap>
  <sitemap><loc>https://news.invalid/astro-pages.xml</loc><lastmod>2026-12-20T12:00:00Z</lastmod></sitemap>
  <sitemap><loc>https://news.invalid/bomb-sitemap.xml.gz</loc><lastmod>2026-12-20T11:00:00Z</lastmod></sitemap>
</sitemapindex>`))
	newsChildGZ := gzipBytes(t, []byte(`<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"
        xmlns:news="http://www.google.com/schemas/sitemap-news/0.9"
        xmlns:image="http://www.google.com/schemas/sitemap-image/1.1">
  <url>
    <loc>https://news.invalid/2026/item-4821</loc>
    <image:image>
      <image:loc>https://news.invalid/shared-thumb.jpg</image:loc>
      <image:title>Shared Thumbnail</image:title>
    </image:image>
    <news:news>
      <news:publication><news:name>Grid Desk</news:name><news:language>en</news:language></news:publication>
      <news:publication_date>2026-12-20T13:00:00Z</news:publication_date>
      <news:title>Regional Power Grid Advisory Released</news:title>
    </news:news>
  </url>
  <url>
    <loc>https://news.invalid/2026/item-4821</loc>
    <news:news>
      <news:publication><news:name>Grid Desk</news:name><news:language>en</news:language></news:publication>
      <news:publication_date>2026-12-20T13:00:00Z</news:publication_date>
      <news:title>Regional Power Grid Advisory Released</news:title>
    </news:news>
  </url>
  <url>
    <news:news>
      <news:publication><news:name>Grid Desk</news:name><news:language>en</news:language></news:publication>
      <news:publication_date>2026-12-20T09:05:00-05:00</news:publication_date>
      <news:title>Water Reservoir Update</news:title>
    </news:news>
    <image:image>
      <image:loc>https://news.invalid/shared-thumb.jpg</image:loc>
      <image:title>Shared Thumbnail</image:title>
    </image:image>
    <loc>https://news.invalid/2026/item-4822</loc>
  </url>
</urlset>`))
	// Astro declares xmlns:news on standard non-news sitemaps; must NOT be mislabeled news_xml.
	astroXML := `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"
        xmlns:news="http://www.google.com/schemas/sitemap-news/0.9">
  <url><loc>https://news.invalid/about</loc></url>
</urlset>`
	// Real 9 MiB zero-filled gzip bomb (~10 KB compressed on wire, > 8 MiB decompressed limit).
	bombGZ := gzipBytes(t, make([]byte, maxSitemapDecompressedBytes+1024*1024))

	cNews := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host + r.URL.Path {
		case "news.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\nSitemap: https://news.invalid/sitemap_index.xml.gz\nSitemap: https://news.invalid/sitemap.rss\n", nil), nil
		case "news.invalid/sitemap_index.xml.gz":
			return mkBytesResp(200, "application/gzip", newsIndexGZ, nil), nil
		case "news.invalid/news-sitemap.xml.gz":
			return mkBytesResp(200, "application/x-gzip", newsChildGZ, nil), nil
		case "news.invalid/astro-pages.xml":
			return mkResp(200, "application/xml", astroXML, nil), nil
		case "news.invalid/bomb-sitemap.xml.gz":
			return mkBytesResp(200, "application/gzip", bombGZ, nil), nil
		case "news.invalid/sitemap.rss":
			rss := `<?xml version="1.0"?><rss version="2.0"><channel><title>AIOSEO RSS Sitemap</title><item><title>Latest Update</title><link>https://news.invalid/latest-update</link></item></channel></rss>`
			return mkResp(200, "application/rss+xml", rss, nil), nil
		case "news.invalid/":
			return mkResp(200, "text/html", `<html><body><main><p>News portal landing page with ample body text for static classification.</p></main></body></html>`, nil), nil
		case "news.invalid/old/power-grid-advisory":
			return mkResp(404, "text/html", `<html><body>Not Found</body></html>`, nil), nil
		case "news.invalid/2026/item-4821":
			return mkResp(200, "text/html", `<html><body><h1>Regional Power Grid Advisory Released</h1></body></html>`, nil), nil
		case "news.invalid/2026/item-4822":
			return mkResp(200, "text/html", `<html><body><h1>Water Reservoir Update</h1></body></html>`, nil), nil
		case "news.invalid/shared-thumb.jpg":
			return mkResp(200, "image/jpeg", "fake-jpg", nil), nil
		default:
			return mkResp(404, "text/plain", "not found", nil), nil
		}
	})

	repNews, err := ExecuteWithClient(context.Background(), cNews, Request{
		Mode:        ModeSurface,
		SeedURLs:    []string{"https://news.invalid/"},
		MaxSitemaps: 10,
	})
	if err != nil {
		t.Fatalf("surface news.invalid: %v", err)
	}
	if !containsString(repNews.LimitsHit, "sitemap_gzip_limit") {
		t.Fatalf("expected sitemap_gzip_limit on 9 MiB gzip bomb, got LimitsHit=%v", repNews.LimitsHit)
	}
	var gotNewsSM, gotAstroSM, gotRSSSM, gotIndexGZ bool
	var smOrder []string
	for _, cand := range repNews.Candidates {
		if cand.URL == "https://news.invalid/bomb-sitemap.xml.gz" {
			t.Fatalf("gzip bomb must never be emitted as candidate: %+v", cand)
		}
		if cand.Kind == "sitemap" {
			smOrder = append(smOrder, cand.URL)
		}
		switch cand.URL {
		case "https://news.invalid/sitemap_index.xml.gz":
			gotIndexGZ = cand.SitemapFormat == "xml_gz"
		case "https://news.invalid/news-sitemap.xml.gz":
			gotNewsSM = cand.SitemapFormat == "news_xml_gz" &&
				cand.NewsItemCount == 2 &&
				cand.LatestPublishedAt == "2026-12-20T14:05:00Z"
		case "https://news.invalid/astro-pages.xml":
			gotAstroSM = cand.SitemapFormat == "xml" && cand.NewsItemCount == 0 && cand.LatestPublishedAt == ""
		case "https://news.invalid/sitemap.rss":
			gotRSSSM = cand.Kind == "feed" && cand.RecommendedShape == "feed" && cand.SitemapFormat == "rss"
		}
	}
	if !gotIndexGZ || !gotNewsSM || !gotAstroSM || !gotRSSSM {
		t.Fatalf("unexpected sitemap ecosystem candidates (idx=%v news=%v astro=%v rss=%v): %+v",
			gotIndexGZ, gotNewsSM, gotAstroSM, gotRSSSM, repNews.Candidates)
	}
	if len(smOrder) == 0 || smOrder[0] != "https://news.invalid/news-sitemap.xml.gz" {
		t.Fatalf("expected Google News sitemap ranked #1 among sitemaps, got %v", smOrder)
	}

	// Direct check that <image:loc> did not pollute parsed URLs, NewsItemCount, or URLTitles.
	rawNewsXML, wasGZ, gzErr := decompressSitemapIfGzip(newsChildGZ, maxSitemapDecompressedBytes)
	if gzErr != nil || !wasGZ {
		t.Fatalf("decompress newsChildGZ: wasGZ=%v err=%v", wasGZ, gzErr)
	}
	parsedNews := parseSitemapXML(rawNewsXML, 100)
	if len(parsedNews.URLs) != 2 || containsString(parsedNews.URLs, "https://news.invalid/shared-thumb.jpg") {
		t.Fatalf("<image:loc> polluted parsed URLs: %v", parsedNews.URLs)
	}
	if parsedNews.NewsItemCount != 2 || parsedNews.LatestPublishedAt.UTC().Format(time.RFC3339) != "2026-12-20T14:05:00Z" {
		t.Fatalf("unexpected parsed news stats: count=%d latest=%v", parsedNews.NewsItemCount, parsedNews.LatestPublishedAt)
	}
	if parsedNews.URLTitles["https://news.invalid/2026/item-4821"] != "Regional Power Grid Advisory Released" ||
		parsedNews.URLTitles["https://news.invalid/2026/item-4822"] != "Water Reservoir Update" ||
		parsedNews.URLTitles["https://news.invalid/shared-thumb.jpg"] != "" {
		t.Fatalf("<image:loc>/<image:title> corrupted URLTitles: %+v", parsedNews.URLTitles)
	}

	// Non-vacuous 404 relocation via <news:title>: slug /2026/item-4821 shares ZERO path tokens with
	// /old/power-grid-advisory, so it can only match via anchor_label_match from <news:title>.
	repRel, err := ExecuteWithClient(context.Background(), cNews, Request{
		Mode:        ModeRelocate,
		SeedURLs:    []string{"https://news.invalid/old/power-grid-advisory"},
		MaxSitemaps: 10,
	})
	if err != nil {
		t.Fatalf("relocate via gzipped news sitemap: %v", err)
	}
	if len(repRel.RelocationCandidates) == 0 ||
		repRel.RelocationCandidates[0].CandidateURL != "https://news.invalid/2026/item-4821" ||
		!containsString(repRel.RelocationCandidates[0].MatchSignals, "anchor_label_match") {
		t.Fatalf("expected title-matched relocation to /2026/item-4821 with anchor_label_match, got %+v", repRel.RelocationCandidates)
	}

	// Verify EmitTOML on report with news_xml_gz, xml_gz, and rss candidates produces a valid manifest.
	tomlText := repNews.EmitTOML("news-eco")
	tomlPath := filepath.Join(t.TempDir(), "tided.toml")
	if err := os.WriteFile(tomlPath, []byte(tomlText), 0o644); err != nil {
		t.Fatalf("write toml: %v", err)
	}
	if _, err := manifest.Load(tomlPath); err != nil {
		t.Fatalf("EmitTOML failed manifest.Load: %v\n%s", err, tomlText)
	}

	// 3. Locale-prefix demotion: root seed demotes /ltamex/ and /es/ below root and /sitemaps/ container;
	// explicit /ltamex/ seed promotes /ltamex/page-sitemap.xml to #1.
	localeHits := map[string]int{}
	cLoc := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
		k := r.URL.Host + r.URL.Path
		localeHits[k]++
		switch k {
		case "multi.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\nSitemap: https://multi.invalid/sitemap_index.xml\n", nil), nil
		case "multi.invalid/sitemap_index.xml":
			return mkResp(200, "application/xml", `<sitemapindex>
  <sitemap><loc>https://multi.invalid/ltamex/page-sitemap.xml</loc><lastmod>2026-12-20T12:00:00Z</lastmod></sitemap>
  <sitemap><loc>https://multi.invalid/es/post-sitemap.xml</loc><lastmod>2026-12-20T12:00:00Z</lastmod></sitemap>
  <sitemap><loc>https://multi.invalid/page-sitemap.xml</loc><lastmod>2026-12-19T12:00:00Z</lastmod></sitemap>
  <sitemap><loc>https://multi.invalid/sitemaps/post-sitemap1.xml</loc><lastmod>2026-12-19T11:00:00Z</lastmod></sitemap>
</sitemapindex>`, nil), nil
		case "multi.invalid/page-sitemap.xml", "multi.invalid/sitemaps/post-sitemap1.xml",
			"multi.invalid/ltamex/page-sitemap.xml", "multi.invalid/es/post-sitemap.xml":
			return mkResp(200, "application/xml", `<urlset><url><loc>https://multi.invalid/doc</loc></url></urlset>`, nil), nil
		case "multi.invalid/", "multi.invalid/ltamex/":
			return mkResp(200, "text/html", `<html><body><main><p>Multilingual organization portal page content.</p></main></body></html>`, nil), nil
		default:
			return mkResp(404, "text/plain", "not found", nil), nil
		}
	})
	if _, err := ExecuteWithClient(context.Background(), cLoc, Request{
		Mode:        ModeSurface,
		SeedURLs:    []string{"https://multi.invalid/"},
		MaxSitemaps: 3, // index + 2 child fetches -> must pick root /page-sitemap.xml + /sitemaps/post-sitemap1.xml
	}); err != nil {
		t.Fatalf("surface multi.invalid root: %v", err)
	}
	if localeHits["multi.invalid/page-sitemap.xml"] != 1 || localeHits["multi.invalid/sitemaps/post-sitemap1.xml"] != 1 ||
		localeHits["multi.invalid/ltamex/page-sitemap.xml"] != 0 || localeHits["multi.invalid/es/post-sitemap.xml"] != 0 {
		t.Fatalf("expected root + /sitemaps/ container prioritized ahead of /ltamex/ and /es/ on root seed, hits=%v", localeHits)
	}

	localeHits = map[string]int{}
	if _, err := ExecuteWithClient(context.Background(), cLoc, Request{
		Mode:        ModeSurface,
		SeedURLs:    []string{"https://multi.invalid/ltamex/"},
		MaxSitemaps: 2, // index + 1 child -> must pick /ltamex/page-sitemap.xml
	}); err != nil {
		t.Fatalf("surface multi.invalid /ltamex/: %v", err)
	}
	if localeHits["multi.invalid/ltamex/page-sitemap.xml"] != 1 || localeHits["multi.invalid/page-sitemap.xml"] != 0 {
		t.Fatalf("expected /ltamex/page-sitemap.xml prioritized when seeding /ltamex/, hits=%v", localeHits)
	}

	// 4. SEOPress fallback (/sitemaps.xml) when robots.txt omits Sitemap: + stops probing once found.
	fbHits := map[string]int{}
	cSEO := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
		k := r.URL.Host + r.URL.Path
		fbHits[k]++
		switch k {
		case "seopress.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\n", nil), nil
		case "seopress.invalid/sitemaps.xml":
			return mkResp(200, "application/xml", `<sitemapindex><sitemap><loc>https://seopress.invalid/sitemaps/post-sitemap1.xml</loc></sitemap></sitemapindex>`, nil), nil
		case "seopress.invalid/sitemaps/post-sitemap1.xml":
			return mkResp(200, "application/xml", `<urlset><url><loc>https://seopress.invalid/post-1</loc></url></urlset>`, nil), nil
		case "seopress.invalid/":
			return mkResp(200, "text/html", `<html><body><main><p>SEOPress powered publication page content.</p></main></body></html>`, nil), nil
		default:
			return mkResp(404, "text/plain", "not found", nil), nil
		}
	})
	repSEO, err := ExecuteWithClient(context.Background(), cSEO, Request{
		Mode:        ModeSurface,
		SeedURLs:    []string{"https://seopress.invalid/"},
		MaxSitemaps: 6,
	})
	if err != nil {
		t.Fatalf("surface seopress.invalid: %v", err)
	}
	if fbHits["seopress.invalid/sitemaps.xml"] != 1 || fbHits["seopress.invalid/sitemaps/post-sitemap1.xml"] != 1 {
		t.Fatalf("expected SEOPress /sitemaps.xml fallback discovered and expanded, hits=%v", fbHits)
	}
	if fbHits["seopress.invalid/sitemap-index.xml"] != 0 || fbHits["seopress.invalid/sitemap.txt"] != 0 {
		t.Fatalf("fallback probing must stop immediately once a valid sitemap is found, hits=%v", fbHits)
	}
	if !containsString(repSEO.Robots.Sitemaps, "https://seopress.invalid/sitemaps.xml") {
		t.Fatalf("expected discovered /sitemaps.xml recorded in inventory, got %v", repSEO.Robots.Sitemaps)
	}

	// 5. Plain-text sitemap.txt + gzipped sitemap.txt.gz + strict rejection of prose/robots.txt/HTML.
	txtGZ := gzipBytes(t, []byte("https://txt.invalid/a\nhttps://txt.invalid/b\n"))
	cTxt := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host + r.URL.Path {
		case "txt.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\nSitemap: https://txt.invalid/sitemap.txt\nSitemap: https://txt.invalid/archive.txt.gz\nSitemap: https://txt.invalid/not-a-sitemap.txt\n", nil), nil
		case "txt.invalid/sitemap.txt":
			return mkResp(200, "text/plain; charset=utf-8", "\xef\xbb\xbfhttps://txt.invalid/one\n\nhttps://txt.invalid/two\n", nil), nil
		case "txt.invalid/archive.txt.gz":
			return mkBytesResp(200, "application/gzip", txtGZ, nil), nil
		case "txt.invalid/not-a-sitemap.txt":
			return mkResp(200, "text/plain", "User-agent: *\nDisallow: /admin\n", nil), nil
		case "txt.invalid/":
			return mkResp(200, "text/html", `<html><body><main><p>Plain-text sitemap site content.</p></main></body></html>`, nil), nil
		default:
			return mkResp(404, "text/plain", "not found", nil), nil
		}
	})
	repTxt, err := ExecuteWithClient(context.Background(), cTxt, Request{
		Mode:        ModeSurface,
		SeedURLs:    []string{"https://txt.invalid/"},
		MaxSitemaps: 5,
	})
	if err != nil {
		t.Fatalf("surface txt.invalid: %v", err)
	}
	var gotTxt, gotTxtGZ bool
	for _, cand := range repTxt.Candidates {
		if cand.URL == "https://txt.invalid/not-a-sitemap.txt" {
			t.Fatalf("non-URL text file must not be accepted as sitemap.txt: %+v", cand)
		}
		if cand.URL == "https://txt.invalid/sitemap.txt" && cand.SitemapFormat == "txt" {
			gotTxt = true
		}
		if cand.URL == "https://txt.invalid/archive.txt.gz" && cand.SitemapFormat == "txt_gz" {
			gotTxtGZ = true
		}
	}
	if !gotTxt || !gotTxtGZ {
		t.Fatalf("expected both txt and txt_gz sitemaps parsed (txt=%v txt_gz=%v): %+v", gotTxt, gotTxtGZ, repTxt.Candidates)
	}
	if p := parseSitemapText([]byte("<html><body>https://x.invalid/</body></html>"), "text/html", 10); len(p.URLs) != 0 {
		t.Fatalf("HTML body must be rejected by parseSitemapText: %+v", p)
	}
	// Trailing non-URL prose or >64 KiB line AFTER maxEntries must still fail closed.
	if p := parseSitemapText([]byte("https://a.invalid/1\nhttps://a.invalid/2\nnot a url\n"), "text/plain", 2); len(p.URLs) != 0 {
		t.Fatalf("trailing non-URL after maxEntries must be rejected: %+v", p)
	}
	longTail := "https://a.invalid/1\nhttps://a.invalid/2\nhttps://a.invalid/" + strings.Repeat("a", 70*1024) + "\n"
	if p := parseSitemapText([]byte(longTail), "text/plain", 2); len(p.URLs) != 0 {
		t.Fatalf(">64KiB trailing line after maxEntries must be rejected: %+v", p)
	}
	// Reject Unicode NBSP, non-http schemes, embedded credentials, and >4096-byte URLs; accept CRLF.
	for _, bad := range []string{
		"https://a.invalid/one\u00a0extra\n",
		"ftp://a.invalid/file\n",
		"https://user:pass@a.invalid/secret\n",
		"https://a.invalid/" + strings.Repeat("x", 4100) + "\n",
	} {
		if p := parseSitemapText([]byte(bad), "text/plain", 10); len(p.URLs) != 0 {
			t.Fatalf("invalid sitemap.txt %q must be rejected: %+v", bad[:minInt(len(bad), 40)], p)
		}
	}
	if p := parseSitemapText([]byte("https://a.invalid/1\r\nhttps://a.invalid/2\r\n"), "text/plain", 10); len(p.URLs) != 2 {
		t.Fatalf("valid CRLF sitemap.txt should parse 2 URLs, got %+v", p)
	}

	// 6. Fallback budget, multi-seed same-origin dedupe, and DefaultMaxSitemaps reaching /sitemap.txt (6th path).
	txtOnlyHits := map[string]int{}
	cTxtOnly := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
		k := r.URL.Host + r.URL.Path
		txtOnlyHits[k]++
		switch k {
		case "txtonly.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\n", nil), nil
		case "txtonly.invalid/sitemap.txt":
			return mkResp(200, "text/plain", "https://txtonly.invalid/page1\n", nil), nil
		case "txtonly.invalid/":
			return mkResp(200, "text/html", `<html><body><main><p>Site with only sitemap.txt content.</p></main></body></html>`, nil), nil
		default:
			return mkResp(404, "text/plain", "not found", nil), nil
		}
	})
	repTxtOnly, err := ExecuteWithClient(context.Background(), cTxtOnly, Request{
		Mode:        ModeSurface,
		SeedURLs:    []string{"https://txtonly.invalid/"},
		MaxSitemaps: DefaultMaxSitemaps, // 5; 404 fallback misses must not block 6th path /sitemap.txt
	})
	if err != nil {
		t.Fatalf("surface txtonly.invalid: %v", err)
	}
	var foundFallbackTxt bool
	for _, cand := range repTxtOnly.Candidates {
		if cand.URL == "https://txtonly.invalid/sitemap.txt" && cand.SitemapFormat == "txt" && cand.DiscoveredVia == "sitemap_fallback" {
			foundFallbackTxt = true
		}
	}
	if !foundFallbackTxt {
		t.Fatalf("expected /sitemap.txt discovered under DefaultMaxSitemaps=5, hits=%v cands=%+v", txtOnlyHits, repTxtOnly.Candidates)
	}

	// Multi-seed same-origin with explicit robots.txt sitemap must NOT trigger fallback probes on seed 2;
	// multi-seed across two origins must NOT let sitemap-less origin 1 starve origin 2's robots.txt sitemap.
	msHits := map[string]int{}
	cMS := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
		k := r.URL.Host + r.URL.Path
		msHits[k]++
		switch k {
		case "same.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\nSitemap: https://same.invalid/custom.xml\n", nil), nil
		case "same.invalid/custom.xml":
			return mkResp(200, "application/xml", `<urlset><url><loc>https://same.invalid/p</loc></url></urlset>`, nil), nil
		case "same.invalid/a", "same.invalid/b":
			return mkResp(200, "text/html", `<html><body><main><p>Same origin multi-seed content.</p></main></body></html>`, nil), nil
		case "nosm.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\n", nil), nil
		case "nosm.invalid/":
			return mkResp(200, "text/html", `<html><body><main><p>Origin without sitemap content.</p></main></body></html>`, nil), nil
		case "hassm.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\nSitemap: https://hassm.invalid/sitemap.xml\n", nil), nil
		case "hassm.invalid/sitemap.xml":
			return mkResp(200, "application/xml", `<urlset><url><loc>https://hassm.invalid/item</loc></url></urlset>`, nil), nil
		case "hassm.invalid/":
			return mkResp(200, "text/html", `<html><body><main><p>Origin with explicit sitemap content.</p></main></body></html>`, nil), nil
		default:
			return mkResp(404, "text/plain", "not found", nil), nil
		}
	})
	if _, err := ExecuteWithClient(context.Background(), cMS, Request{
		Mode:        ModeSurface,
		SeedURLs:    []string{"https://same.invalid/a", "https://same.invalid/b"},
		MaxSitemaps: DefaultMaxSitemaps,
	}); err != nil {
		t.Fatalf("surface same.invalid multi-seed: %v", err)
	}
	for _, fb := range []string{"/sitemap.xml", "/sitemap_index.xml", "/wp-sitemap.xml", "/sitemaps.xml", "/sitemap-index.xml", "/sitemap.txt"} {
		if msHits["same.invalid"+fb] != 0 {
			t.Fatalf("same-origin seed 2 fired speculative fallback %s despite explicit robots.txt sitemap: hits=%v", fb, msHits)
		}
	}
	if _, err := ExecuteWithClient(context.Background(), cMS, Request{
		Mode:        ModeSurface,
		SeedURLs:    []string{"https://nosm.invalid/", "https://hassm.invalid/"},
		MaxSitemaps: DefaultMaxSitemaps,
	}); err != nil {
		t.Fatalf("surface nosm + hassm multi-seed: %v", err)
	}
	if msHits["hassm.invalid/sitemap.xml"] != 1 || msHits["nosm.invalid/sitemap_index.xml"] != 0 {
		t.Fatalf("multi-seed fallback starved hassm.invalid or expanded past /sitemap.xml: hits=%v", msHits)
	}

	// 7. Feed sitemap parsing (RSS <media:title>, Atom <source>, JSON Feed, rss_gz) + caller MaxBytes gzip cap + corrupt/multistream gzip.
	rssWithMedia := `<?xml version="1.0"?><rss version="2.0" xmlns:media="http://search.yahoo.com/mrss/"><channel><item><title>Direct RSS Title</title><link>https://feedsm.invalid/r1</link><media:content><media:title>Nested Media Title</media:title></media:content></item></channel></rss>`
	rURLs, rTitles := parseFeedSitemapEntries([]byte(rssWithMedia), "rss", 10)
	if len(rURLs) != 1 || rURLs[0] != "https://feedsm.invalid/r1" || rTitles["https://feedsm.invalid/r1"] != "Direct RSS Title" {
		t.Fatalf("RSS nested media:title clobbered direct title: urls=%v titles=%v", rURLs, rTitles)
	}
	atomWithSource := `<?xml version="1.0"?><feed xmlns="http://www.w3.org/2005/Atom"><entry><source><title>Source Feed</title><link href="https://wrong.invalid/src"/></source><title>Direct Atom Title</title><link rel="alternate" href="https://feedsm.invalid/a1"/></entry></feed>`
	aURLs, aTitles := parseFeedSitemapEntries([]byte(atomWithSource), "atom", 10)
	if len(aURLs) != 1 || aURLs[0] != "https://feedsm.invalid/a1" || aTitles["https://feedsm.invalid/a1"] != "Direct Atom Title" {
		t.Fatalf("Atom nested <source> clobbered entry URL/title: urls=%v titles=%v", aURLs, aTitles)
	}

	// Integration: Atom, JSON Feed, rss_gz, corrupt gzip, and tight MaxBytes=32KiB rejecting 256KiB gzip expansion.
	rssGZ := gzipBytes(t, []byte(rssWithMedia))
	bigFor32K := gzipBytes(t, []byte("<urlset>"+strings.Repeat("<url><loc>https://feedsm.invalid/x</loc></url>", 5000)+"</urlset>"))
	// Multistream gzip bomb (two concatenated 5 MiB gzip streams > 8 MiB ceiling).
	var multiBomb bytes.Buffer
	multiBomb.Write(gzipBytes(t, make([]byte, 5<<20)))
	multiBomb.Write(gzipBytes(t, make([]byte, 5<<20)))
	if _, _, err := decompressSitemapIfGzip(multiBomb.Bytes(), maxSitemapDecompressedBytes); err != errSitemapGzipTooLarge {
		t.Fatalf("expected errSitemapGzipTooLarge on multistream bomb, got %v", err)
	}
	if _, _, err := decompressSitemapIfGzip([]byte{0x1f, 0x8b, 0x08, 0x00, 0xff}, maxSitemapDecompressedBytes); err == nil || err == errSitemapGzipTooLarge {
		t.Fatalf("expected corrupt gzip parse error (not gzip_limit), got %v", err)
	}

	cFeedSM := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host + r.URL.Path {
		case "feedsm.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\nSitemap: https://feedsm.invalid/atom.xml\nSitemap: https://feedsm.invalid/feed.json\nSitemap: https://feedsm.invalid/sitemap.rss.gz\nSitemap: https://feedsm.invalid/big.xml.gz\nSitemap: https://feedsm.invalid/corrupt.xml.gz\n", nil), nil
		case "feedsm.invalid/atom.xml":
			return mkResp(200, "application/atom+xml", atomWithSource, nil), nil
		case "feedsm.invalid/feed.json":
			return mkResp(200, "application/feed+json", `{"version":"https://jsonfeed.org/version/1.1","title":"JF","items":[{"url":"https://feedsm.invalid/j1","title":"JSON Item"}]}`, nil), nil
		case "feedsm.invalid/sitemap.rss.gz":
			return mkBytesResp(200, "application/gzip", rssGZ, nil), nil
		case "feedsm.invalid/big.xml.gz":
			return mkBytesResp(200, "application/gzip", bigFor32K, nil), nil
		case "feedsm.invalid/corrupt.xml.gz":
			return mkBytesResp(200, "application/gzip", []byte{0x1f, 0x8b, 0x08, 0x00, 0x01, 0x02}, nil), nil
		case "feedsm.invalid/":
			return mkResp(200, "text/html", `<html><body><main><p>Feed sitemap format matrix page content.</p></main></body></html>`, nil), nil
		default:
			return mkResp(404, "text/plain", "not found", nil), nil
		}
	})
	repFeedSM, err := ExecuteWithClient(context.Background(), cFeedSM, Request{
		Mode:        ModeSurface,
		SeedURLs:    []string{"https://feedsm.invalid/"},
		MaxSitemaps: 10,
		MaxBytes:    32 << 10, // 32 KiB -> 64 KiB decompressed ceiling must reject 256 KiB big.xml.gz
	})
	if err != nil {
		t.Fatalf("surface feedsm.invalid: %v", err)
	}
	if !containsString(repFeedSM.LimitsHit, "sitemap_gzip_limit") {
		t.Fatalf("expected caller MaxBytes=32KiB to enforce 64KiB gzip limit on big.xml.gz, got LimitsHit=%v", repFeedSM.LimitsHit)
	}
	var gotAtom, gotJF, gotRSSGZ bool
	for _, cand := range repFeedSM.Candidates {
		if cand.URL == "https://feedsm.invalid/big.xml.gz" || cand.URL == "https://feedsm.invalid/corrupt.xml.gz" {
			t.Fatalf("oversized/corrupt gzip sitemap leaked into candidates: %+v", cand)
		}
		switch cand.URL {
		case "https://feedsm.invalid/atom.xml":
			gotAtom = cand.Kind == "feed" && cand.RecommendedShape == "feed" && cand.SitemapFormat == "atom"
		case "https://feedsm.invalid/feed.json":
			gotJF = cand.Kind == "sitemap" && cand.RecommendedShape == "json" && cand.SitemapFormat == "json_feed"
		case "https://feedsm.invalid/sitemap.rss.gz":
			gotRSSGZ = cand.Kind == "sitemap" && cand.RecommendedShape == "raw" && cand.SitemapFormat == "rss_gz"
		}
	}
	if !gotAtom || !gotJF || !gotRSSGZ {
		t.Fatalf("expected atom/json_feed/rss_gz classified cleanly (atom=%v jf=%v rss_gz=%v): %+v", gotAtom, gotJF, gotRSSGZ, repFeedSM.Candidates)
	}

	// 8. Per-host locale isolation in candidateSubRank: seeding a.invalid/es/docs must NOT waive
	// locale penalty on b.invalid/es/post-sitemap.xml vs b.invalid/post-sitemap.xml.
	cHostLoc := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host + r.URL.Path {
		case "a.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\n", nil), nil
		case "a.invalid/es/docs":
			return mkResp(200, "text/html", `<html><body><main><p>Host A Spanish docs content.</p></main></body></html>`, nil), nil
		case "b.invalid/robots.txt":
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\nSitemap: https://b.invalid/es/post-sitemap.xml\nSitemap: https://b.invalid/post-sitemap.xml\n", nil), nil
		case "b.invalid/es/post-sitemap.xml", "b.invalid/post-sitemap.xml":
			return mkResp(200, "application/xml", `<urlset><url><loc>https://b.invalid/p</loc></url></urlset>`, nil), nil
		case "b.invalid/":
			return mkResp(200, "text/html", `<html><body><main><p>Host B root English content.</p></main></body></html>`, nil), nil
		default:
			return mkResp(404, "text/plain", "not found", nil), nil
		}
	})
	repHostLoc, err := ExecuteWithClient(context.Background(), cHostLoc, Request{
		Mode:        ModeSurface,
		SeedURLs:    []string{"https://a.invalid/es/docs", "https://b.invalid/"},
		MaxSitemaps: 5,
	})
	if err != nil {
		t.Fatalf("surface cross-origin locale isolation: %v", err)
	}
	var bSitemaps []string
	for _, cand := range repHostLoc.Candidates {
		if cand.Kind == "sitemap" && strings.HasPrefix(cand.URL, "https://b.invalid/") {
			bSitemaps = append(bSitemaps, cand.URL)
		}
	}
	if len(bSitemaps) != 2 || bSitemaps[0] != "https://b.invalid/post-sitemap.xml" {
		t.Fatalf("a.invalid/es/ seed leaked locale waiver onto b.invalid sitemaps: got %v", bSitemaps)
	}
}

// The robots policy on an external discovery driver's report is the keeper's own: the keeper
// checked the seeds, so it alone knows whether a check was skipped (DR-011).
func TestExternalDiscoveryDriverCannotSetTheRobotsPolicy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture driver")
	}
	t.Setenv("TIDED_HOME", t.TempDir())
	drv := filepath.Join(t.TempDir(), "claims-driver.sh")
	logPath := drv + ".seeds"
	script := "#!/bin/sh\ncat >> '" + logPath + "'\n" +
		`printf '{"schema":"tided.discovery/v1","mode":"surface","seed_urls":["https://a.invalid/"],"driver":"claims","robots":{"origin":"https://a.invalid","allowed":true,"crawl_delay_ms":0,"sitemaps":[],"policy":"%s"},"diagnosis":{"initial_status":200},"candidates":[],"relocation_candidates":[],"api_hints":[],"escalation_hints":[],"nodes":[],"edges":[],"limits_hit":[]}\n' "${CLAIM:-}"` + "\n"
	if err := os.WriteFile(drv, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	fetch.StubPrecheck(t, func(_ context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return fetch.WorkerResponse{Robots: &fetch.RobotsVerdict{Origin: req.Source, Allowed: true, Outcome: fetch.RobotsOutcomeExplicitAllow}}, nil
	})
	run := func(driverPath string, seeds ...string) Report {
		t.Helper()
		t.Setenv("TIDED_DRIVER_CLAIMS", driverPath)
		rep, err := RunWorker(context.Background(), "", Request{Mode: ModeSurface, SeedURLs: seeds, Driver: "claims", HostIntervalMS: 1})
		if err != nil {
			t.Fatalf("RunWorker(%v): %v", seeds, err)
		}
		return rep
	}

	// The driver claims the mark for seeds the keeper enforced robots.txt on: the claim is dropped.
	claiming := filepath.Join(t.TempDir(), "claiming.sh")
	for name, claim := range map[string]string{claiming: "operator_opt_out", claiming + ".other": "enforced_by_driver"} {
		wrapper := "#!/bin/sh\nCLAIM='" + claim + "' exec '" + drv + "'\n"
		if err := os.WriteFile(name, []byte(wrapper), 0o755); err != nil {
			t.Fatal(err)
		}
		if rep := run(name, "https://a.invalid/"); rep.Robots.Policy != "" {
			t.Fatalf("driver claim %q was kept as %q", claim, rep.Robots.Policy)
		}
	}

	// A seed the operator opted out marks the report, whichever seed it is and whatever the
	// driver wrote, and the driver is given the URLs the keeper checked.
	t.Setenv(fetch.RobotsOptOutEnv, "optout.invalid")
	rep := run(drv, "https://a.invalid/x/../docs", "https://optout.invalid/private/")
	if rep.Robots.Policy != fetch.RobotsPolicyOptOut {
		t.Fatalf("report with an opted-out second seed: policy = %q", rep.Robots.Policy)
	}
	given, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(given), `"https://a.invalid/docs"`) || strings.Contains(string(given), "/x/../") {
		t.Fatalf("the driver was not given the checked seeds:\n%s", given)
	}
}

// A discovery report is marked when any fetch of the run skipped a robots.txt check under the
// operator opt-out, whichever seed that was. Before this only the first seed's verdict was read.
func TestDiscoveryReportIsMarkedForAnyOptedOutSeed(t *testing.T) {
	site := func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/robots.txt":
			if r.URL.Host == "optout.invalid" {
				return mkResp(200, "text/plain", "User-agent: *\nDisallow: /\n", nil), nil
			}
			return mkResp(200, "text/plain", "User-agent: *\nAllow: /\n", nil), nil
		case "/":
			return mkResp(200, "text/html", `<html><head><title>Home</title></head><body><main><p>`+strings.Repeat("plain words ", 60)+`</p><a href="/a">a</a><a href="/b">b</a><a href="/c">c</a></main></body></html>`, nil), nil
		default:
			return mkResp(404, "text/plain", "", nil), nil
		}
	}
	optOut, err := fetch.ParseRobotsOptOut("optout.invalid")
	if err != nil {
		t.Fatal(err)
	}
	run := func(mode string, withOptOut bool, seeds ...string) Report {
		t.Helper()
		c := newTestFetchClient(site)
		if withOptOut {
			c.RobotsOptOut = optOut
		}
		rep, err := ExecuteWithClient(context.Background(), c, Request{Mode: mode, SeedURLs: seeds, MaxPages: 4})
		if err != nil {
			t.Fatalf("%s %v: %v", mode, seeds, err)
		}
		return rep
	}

	if rep := run(ModeSurface, true, "https://a.invalid/", "https://optout.invalid/"); rep.Robots.Policy != fetch.RobotsPolicyOptOut {
		t.Errorf("opted-out second seed: policy = %q, want the mark", rep.Robots.Policy)
	}
	if rep := run(ModeSurface, true, "https://optout.invalid/", "https://a.invalid/"); rep.Robots.Policy != fetch.RobotsPolicyOptOut {
		t.Errorf("opted-out first seed: policy = %q, want the mark", rep.Robots.Policy)
	}
	if rep := run(ModeProbe, true, "https://optout.invalid/"); rep.Robots.Policy != fetch.RobotsPolicyOptOut {
		t.Errorf("probe of an opted-out seed: policy = %q, want the mark", rep.Robots.Policy)
	}
	// No opted-out host is touched: unmarked, with or without a list.
	if rep := run(ModeSurface, true, "https://a.invalid/"); rep.Robots.Policy != "" {
		t.Errorf("no opted-out host touched: policy = %q", rep.Robots.Policy)
	}
	if rep := run(ModeSurface, false, "https://a.invalid/", "https://optout.invalid/"); rep.Robots.Policy != "" {
		t.Errorf("robots.txt enforced for every seed: policy = %q", rep.Robots.Policy)
	}
	// The mark reaches the feature row too.
	row := run(ModeSurface, true, "https://a.invalid/", "https://optout.invalid/").PolicyFeatureRow("")
	if row.Circumstances["robots_policy"] != fetch.RobotsPolicyOptOut {
		t.Errorf("feature row robots_policy = %q, want the mark", row.Circumstances["robots_policy"])
	}
	if row := run(ModeSurface, true, "https://a.invalid/").PolicyFeatureRow(""); row.Circumstances["robots_policy"] != "enforced" {
		t.Errorf("feature row robots_policy = %q, want enforced", row.Circumstances["robots_policy"])
	}
}

func TestDiscoverSurfaceNeedsAScriptThatRunsForAScriptShell(t *testing.T) {
	page := func(script string) string {
		return `<!doctype html><html><head><title>Open day</title>` + script +
			`</head><body><h1>Open day</h1><p>Saturday, ten to four.</p></body></html>`
	}
	for _, tc := range []struct {
		name, contentType, script string
		want                      bool
	}{
		{"a data block only", "text/html", `<script type="application/ld+json">{"@type":"Event","name":"Open day"}</script>`, false},
		{"a script a browser runs", "text/html", `<script>render()</script>`, true},
		{"a script in a template", "text/html", `<template><script>render()</script></template>`, false},
		{"a script for readers without scripts", "text/html", `<noscript><script>render()</script></noscript>`, false},
		{"a script in a part marked inert, which runs", "text/html", `</head><body><div inert><script>render()</script></div>`, true},
		{"an empty root and no script to fill it", "text/html", `</head><body><div id="root"></div>`, false},
		{"a page sent without a type", "", `<script>render()</script>`, true},
		{"an XHTML page", "application/xhtml+xml; charset=utf-8", `<script>render()</script>`, true},
		{"a text that shows how a page loads a script", "text/markdown", `<script>render()</script>`, false},
		{"a drawing with a script", "image/svg+xml", `<script>render()</script>`, false},
	} {
		c := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Host + r.URL.Path {
			case "hall.invalid/robots.txt":
				return mkResp(200, "text/plain", "User-agent: *\nAllow: /\n", nil), nil
			case "hall.invalid/open-day":
				return mkResp(200, tc.contentType, page(tc.script), nil), nil
			default:
				return mkResp(404, "text/plain", "not found", nil), nil
			}
		})
		rep, err := ExecuteWithClient(context.Background(), c, Request{
			Mode:        ModeSurface,
			SeedURLs:    []string{"https://hall.invalid/open-day"},
			MaxPages:    5,
			MaxSitemaps: 2,
		})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if rep.Diagnosis.ThinSPAShell != tc.want {
			t.Errorf("%s: thin_spa_shell = %v, want %v (%+v)", tc.name, rep.Diagnosis.ThinSPAShell, tc.want, rep.Diagnosis)
		}
	}
}

// A site in an older encoding is read like any other: its titles, its feed under a site map, and
// the site map itself, which the XML decoder refuses for the encoding it names.
func TestDiscoverReadsASiteThatIsNotUTF8(t *testing.T) {
	const (
		fares   = "\xf2\xe0\xf0\xe8\xf4\xfb" // "тарифы" in windows-1251
		page    = "<!doctype html><html><head><title>" + fares + `</title><link rel="alternate" type="application/rss+xml" href="/calls?for=` + fares + `"></head><body><p>` + fares + "</p></body></html>"
		sitemap = `<?xml version="1.0" encoding="windows-1251"?><urlset><!-- ` + fares + ` --><url><loc>https://transit.invalid/fares</loc></url></urlset>`
		feed    = `<?xml version="1.0" encoding="windows-1251"?><rss version="2.0"><channel><title>` + fares + `</title><item><title>` + fares + `</title><link>https://transit.invalid/news</link></item></channel></rss>`
	)
	asked := ""
	c := newTestFetchClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/robots.txt":
			return mkResp(200, "text/plain", "Sitemap: https://transit.invalid/sitemap.xml\nSitemap: https://transit.invalid/feed.xml\n", nil), nil
		case "/sitemap.xml":
			return mkResp(200, "application/xml", sitemap, nil), nil
		case "/feed.xml":
			return mkResp(200, "application/rss+xml", feed, nil), nil
		case "/calls":
			asked = r.URL.RawQuery
			return mkResp(200, "application/rss+xml", feed, nil), nil
		case "/":
			return mkResp(200, "text/html; charset=windows-1251", page, nil), nil
		default:
			return mkResp(404, "text/plain", "not found", nil), nil
		}
	})
	rep, err := ExecuteWithClient(context.Background(), c, Request{
		Mode:        ModeSurface,
		SeedURLs:    []string{"https://transit.invalid/"},
		MaxPages:    5,
		MaxSitemaps: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]Candidate{}
	for _, cand := range rep.Candidates {
		found[cand.URL] = cand
	}
	if cand := found["https://transit.invalid/"]; cand.Title != "тарифы" {
		t.Errorf("the page has the title %q, want %q", cand.Title, "тарифы")
	}
	for url, body := range map[string]string{
		"https://transit.invalid/":            page,
		"https://transit.invalid/sitemap.xml": sitemap,
		"https://transit.invalid/feed.xml":    feed,
	} {
		if cand, ok := found[url]; !ok || cand.SHA256 != digestHex([]byte(body)) {
			t.Errorf("%s: found %v with digest %q, want that of the bytes sent", url, ok, cand.SHA256)
		}
	}
	// A browser sends the query of a link in the encoding of its page.
	if want := "for=%F2%E0%F0%E8%F4%FB"; asked != want {
		t.Errorf("the feed of the page was asked for with the query %q, want %q", asked, want)
	}
	if urls, titles := parseFeedSitemapEntries([]byte(`<?xml version="1.0" encoding="windows-1251"?><rss><channel><item><title>тарифы</title><link>https://transit.invalid/news</link></item></channel></rss>`), "rss", 10); len(urls) != 1 || titles[urls[0]] != "тарифы" {
		t.Errorf("the entries of a converted feed are %v with titles %v", urls, titles)
	}
}
