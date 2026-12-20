package discover

import (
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
