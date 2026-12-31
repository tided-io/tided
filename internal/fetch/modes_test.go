package fetch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestDriverValidationAndResolution(t *testing.T) {
	for _, good := range []string{"", "http", "chrome", "playwright", "selenium", "my-engine_2"} {
		if err := ValidateDriver(good); err != nil {
			t.Fatalf("ValidateDriver(%q) unexpected err: %v", good, err)
		}
	}
	for _, bad := range []string{"../evil", "/bin/sh", "./driver.sh", "pw;id", "UPPER", "has space", "-leading"} {
		if err := ValidateDriver(bad); err == nil {
			t.Fatalf("ValidateDriver(%q) expected error, got nil", bad)
		}
	}

	// Missing external driver fails closed.
	t.Setenv("TIDED_DRIVER_UNINSTALLED_TEST", "")
	if _, err := ResolveExternalDriver("uninstalled-test"); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("ResolveExternalDriver missing err = %v", err)
	}

	// Valid executable pointed by TIDED_DRIVER_<NAME> resolves cleanly.
	dir := t.TempDir()
	bin := filepath.Join(dir, "my-driver.sh")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TIDED_DRIVER_DEMO_DRV", bin)
	got, err := ResolveExternalDriver("demo-drv")
	if err != nil || got != bin {
		t.Fatalf("ResolveExternalDriver = (%q, %v), want (%q, nil)", got, err, bin)
	}

	// Non-executable file fails closed on Unix.
	if runtime.GOOS != "windows" {
		nonExec := filepath.Join(dir, "not-exec")
		if err := os.WriteFile(nonExec, []byte("plain"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TIDED_DRIVER_NONEXEC", nonExec)
		if _, err := ResolveExternalDriver("nonexec"); err == nil {
			t.Fatal("expected error for non-executable external driver")
		}
	}
}

func TestValidateRenderWaitCaptureAndTools(t *testing.T) {
	if d, err := ValidateRenderWait("2500ms"); err != nil || d != 2500*time.Millisecond {
		t.Fatalf("ValidateRenderWait(2500ms) = (%v, %v)", d, err)
	}
	if _, err := ValidateRenderWait("-1s"); err == nil {
		t.Fatal("expected error for negative render_wait")
	}
	if _, err := ValidateRenderWait("61s"); err == nil {
		t.Fatal("expected error for render_wait > 60s")
	}
	for _, good := range []string{"", CaptureSnapshot, CapturePackage, CaptureScreenshot} {
		if err := ValidateCapture(good); err != nil {
			t.Fatalf("ValidateCapture(%q) err: %v", good, err)
		}
	}
	if err := ValidateCapture("bogus"); err == nil {
		t.Fatal("expected error for unknown capture mode")
	}
	tools, err := ValidateTools([]string{"screenshot", "redirect_trace", "screenshot"})
	if err != nil || len(tools) != 2 || tools[0] != ToolRedirectTrace || tools[1] != ToolScreenshot {
		t.Fatalf("ValidateTools = (%v, %v)", tools, err)
	}
	if _, err := ValidateTools([]string{"unknown_tool"}); err == nil {
		t.Fatal("expected error for unknown tool")
	}
}

func TestRedirectCookieNameRedactionAndStaticHTML(t *testing.T) {
	hdr := http.Header{}
	hdr.Add("Set-Cookie", "session_id=SUPER_SECRET_TOKEN_123; HttpOnly; Secure")
	hdr.Add("Set-Cookie", "pref=dark; Path=/")
	hdr.Add("Set-Cookie", "session_id=ROTATED_SECRET_456")

	names := extractCookieNames(hdr)
	if len(names) != 2 || names[0] != "pref" || names[1] != "session_id" {
		t.Fatalf("cookie names = %v, want [pref session_id]", names)
	}

	trace := RedirectTrace{
		Schema:     RedirectTraceSchema,
		InitialURL: "https://a.example.org/start",
		FinalURL:   "https://b.example.org/end",
		HopCount:   2,
		Complete:   true,
		Hops: []RedirectHop{
			{Hop: 1, URL: "https://a.example.org/start", Status: 302, Mechanism: "http_redirect", LocationRaw: "https://b.example.org/end", LocationResolved: "https://b.example.org/end", SetCookieNames: names},
			{Hop: 2, URL: "https://b.example.org/end", Status: 200, Mechanism: "final_response", ContentType: "text/html"},
		},
		MetaRefreshTargets:   []MetaRefresh{},
		JSRedirectIndicators: []string{},
	}
	raw, err := trace.MarshalCanonical()
	if err != nil {
		t.Fatalf("MarshalCanonical: %v", err)
	}
	if bytes.Contains(raw, []byte("SUPER_SECRET_TOKEN_123")) || bytes.Contains(raw, []byte("ROTATED_SECRET_456")) || bytes.Contains(raw, []byte("dark")) {
		t.Fatalf("redirect trace leaked cookie value: %s", string(raw))
	}

	pageHTML := []byte(`<!doctype html><html><head>
<base href="https://b.example.org/app/">
<meta http-equiv="refresh" content="5; url='next/landing'">
<script type="application/json">{"note":"location.replace(ignored)"}</script>
<script>window.location = "/go"; location.replace("https://c.example.org/");</script>
</head><body></body></html>`)
	metas, jsInd := InspectHTMLRedirects(pageHTML, "https://b.example.org/end")
	if len(metas) != 1 || metas[0].DelaySeconds != 5 || metas[0].ResolvedTarget != "https://b.example.org/app/next/landing" {
		t.Fatalf("unexpected meta refresh targets: %+v", metas)
	}
	if len(jsInd) != 2 || jsInd[0] != "location.replace" || jsInd[1] != "window.location" {
		t.Fatalf("unexpected js redirect indicators: %v", jsInd)
	}
}

func TestBuildCapturePackageAndScreenshotBundles(t *testing.T) {
	htmlBody := []byte(`<!doctype html><html><body>
<h1>Routes</h1>
<figure><img src="/img/plane.jpg" alt="Jet"><figcaption>Cabin</figcaption></figure>
<table><tr><th>Route</th><th>Fare</th></tr><tr><td>SLC-TYO</td><td>USD 540</td></tr></table>
<input type="password" value="DO_NOT_LEAK_PASS">
<iframe src="/auth"></iframe>
<script>fetch("https://api.example.org/fares");</script>
<a href="/deals">Deals</a>
</body></html>`)

	fakePNG := []byte("\x89PNG\r\n\x1a\nfake-png-bytes")
	trace := &RedirectTrace{
		Schema:               RedirectTraceSchema,
		InitialURL:           "https://fares.example.org/",
		FinalURL:             "https://fares.example.org/routes",
		HopCount:             2,
		Complete:             true,
		Hops:                 []RedirectHop{{Hop: 1, Status: 302}, {Hop: 2, Status: 200}},
		MetaRefreshTargets:   []MetaRefresh{{DelaySeconds: 0, RawTarget: "/x"}},
		JSRedirectIndicators: []string{"location.replace"},
	}

	files, err := BuildCapturePackage(context.Background(), PackageBuildInput{
		RawBody:      htmlBody,
		ContentType:  "text/html",
		FinalURL:     "https://fares.example.org/routes",
		HTTPStatus:   200,
		Rendered:     false,
		RenderWaitMS: 2500,
		Driver:       "http",
		Tools:        []string{ToolRedirectTrace, ToolScreenshot},
		Trace:        trace,
		Screenshot:   fakePNG,
	})
	if err != nil {
		t.Fatalf("BuildCapturePackage: %v", err)
	}

	byPath := map[string]WorkerFile{}
	for _, f := range files {
		byPath[f.Path] = f
	}
	for _, wantPath := range []string{"index", "raw.html", "components.json", "links.txt", "redirects.json", "screenshot.png"} {
		if _, ok := byPath[wantPath]; !ok {
			t.Fatalf("package missing expected artifact %q; have %v", wantPath, byPath)
		}
	}
	if bytes.Contains(byPath["components.json"].Content, []byte("DO_NOT_LEAK_PASS")) {
		t.Fatal("package components.json leaked redacted password value")
	}

	var manifest CapturePackageManifest
	if err := json.Unmarshal(byPath["index"].Content, &manifest); err != nil {
		t.Fatalf("unmarshal package manifest: %v", err)
	}
	if manifest.Schema != CapturePackageSchema || manifest.Capture != CapturePackage || len(manifest.Artifacts) != 5 {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
	f := manifest.Features
	if f.HTTPStatus != 200 || f.RedirectHops != 2 || f.MetaRefreshCount != 1 || f.JSRedirectIndicatorCount != 1 ||
		f.TablesCount != 1 || f.MediaCount != 1 || f.ControlsCount != 1 || f.FramesCount != 1 || f.ScriptsCount != 1 || !f.ScreenshotCaptured {
		t.Fatalf("unexpected Graphula-ready package features: %+v", f)
	}

	// Screenshot-only bundle
	shotFiles, err := BuildCaptureScreenshot(fakePNG, "https://fares.example.org/routes", "1440,900", 1500, "chrome")
	if err != nil {
		t.Fatalf("BuildCaptureScreenshot: %v", err)
	}
	if len(shotFiles) != 2 || shotFiles[0].Path != "index" || shotFiles[1].Path != "screenshot.png" {
		t.Fatalf("unexpected screenshot files: %+v", shotFiles)
	}
	var shotMan CaptureScreenshotManifest
	if err := json.Unmarshal(shotFiles[0].Content, &shotMan); err != nil {
		t.Fatalf("unmarshal screenshot manifest: %v", err)
	}
	if shotMan.Schema != CaptureScreenshotSchema || shotMan.Screenshot.Bytes != len(fakePNG) || shotMan.RenderWaitMS != 1500 {
		t.Fatalf("unexpected screenshot manifest: %+v", shotMan)
	}
}

func TestRunWorkerExternalDriverIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture driver")
	}
	dir := t.TempDir()
	drv := filepath.Join(dir, "fake-driver.sh")
	script := `#!/bin/sh
set -eu
if [ "${1:-}" != "fetch-worker" ]; then
  echo "missing fetch-worker arg" >&2
  exit 2
fi
if [ -n "${TIDED_HOME:-}" ]; then
  echo "TIDED_HOME leaked into external driver" >&2
  exit 3
fi
exec python3 -c '
import base64, json, sys
req = json.loads(sys.stdin.read())
payload = json.dumps({
    "seen_driver": req.get("driver"),
    "seen_wait_ms": req.get("render_wait_ms"),
    "seen_capture": req.get("capture"),
    "seen_tools": req.get("tools"),
}).encode("utf-8")
print(json.dumps({
    "files": [{"path": "index", "content": base64.b64encode(payload).decode("ascii"), "mime_type": "application/json"}],
    "final_url": req.get("source"),
    "content_type": "application/json",
    "raw_bytes": len(payload),
}))
'
`
	if err := os.WriteFile(drv, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TIDED_HOME", "/should/never/leak")
	t.Setenv("TIDED_DRIVER_DEMO", drv)
	allowAllPrecheck(t)
	freshPacer(t)

	resp, err := RunWorker(context.Background(), "", WorkerRequest{
		Source:       "https://example.org/fares",
		Shape:        "components",
		Driver:       "demo",
		RenderWaitMS: 2500,
		Capture:      CapturePackage,
		Tools:        []string{ToolRedirectTrace},
	})
	if err != nil {
		t.Fatalf("RunWorker external driver: %v", err)
	}
	if len(resp.Files) != 1 {
		t.Fatalf("files = %d, want 1", len(resp.Files))
	}
	var echo map[string]any
	if err := json.Unmarshal(resp.Files[0].Content, &echo); err != nil {
		t.Fatalf("unmarshal echo: %v", err)
	}
	if echo["seen_driver"] != "demo" || echo["seen_wait_ms"] != float64(2500) || echo["seen_capture"] != "package" {
		t.Fatalf("unexpected external driver echo: %+v", echo)
	}

	// Relative path in TIDED_DRIVER_<SLUG> must canonicalize to an absolute path before cmd.Dir=tmpDir.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	t.Setenv("TIDED_DRIVER_RELDEMO", "./fake-driver.sh")
	relResp, err := RunWorker(context.Background(), "", WorkerRequest{
		Source: "https://example.org/rel",
		Shape:  "components",
		Driver: "reldemo",
	})
	if err != nil {
		t.Fatalf("RunWorker with relative external driver path failed: %v", err)
	}
	if len(relResp.Files) != 1 {
		t.Fatalf("relative external driver files = %d, want 1", len(relResp.Files))
	}

	// ExecuteWorkerWithClient fails closed when shape=pages is combined with capture=package/screenshot or tools.
	if resp := ExecuteWorkerWithClient(context.Background(), NewClient(), WorkerRequest{
		Source:  "https://example.org/docs/",
		Shape:   "pages",
		Capture: CaptureScreenshot,
	}); resp.Error == "" {
		t.Fatal("expected ExecuteWorkerWithClient error for shape=pages + capture=screenshot")
	}
}

func TestCrawlerCoreTemplateDriverExecutesCleanly(t *testing.T) {
	drv, err := filepath.Abs(filepath.Join("..", "..", "examples", "crawler-core-template", "drivers", "template-driver.sh"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TIDED_HOME", "/should/never/leak")
	t.Setenv("TIDED_DRIVER_TEMPLATE_TEST", drv)
	allowAllPrecheck(t)
	freshPacer(t)
	resp, err := RunWorker(context.Background(), "", WorkerRequest{
		Source:       "https://custom.example.org/feed",
		Shape:        "components",
		Driver:       "template-test",
		RenderWaitMS: 2000,
		Capture:      CapturePackage,
	})
	if err != nil {
		t.Fatalf("RunWorker(template-driver.sh): %v", err)
	}
	if len(resp.Files) != 1 || resp.Files[0].Path != "index" {
		t.Fatalf("unexpected template driver files: %+v", resp.Files)
	}
}

// A driver can have its browser in a process group of its own, where only the driver can end it.
func TestADriverIsAskedToStopBeforeItIsKilled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fixture is a shell script")
	}
	freshPacer(t)
	c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) { return textResponse(404, "text/plain", ""), nil })
	clientPrecheck(t, c)
	dir := t.TempDir()
	drv, ready, ended := filepath.Join(dir, "tided-driver-gatedemo"), filepath.Join(dir, "ready"), filepath.Join(dir, "ended")
	script := "#!/bin/sh\ntrap 'echo > \"" + ended + "\"; exit 0' TERM\necho > \"" + ready + "\"\nwhile :; do sleep 0.02; done\n"
	if err := os.WriteFile(drv, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TIDED_DRIVER_GATEDEMO", drv)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(ready); err == nil {
				cancel()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	if resp, err := RunWorker(ctx, "", WorkerRequest{Source: "https://example.org/open", Shape: "page", Driver: "gatedemo"}); err == nil {
		t.Fatalf("a cancelled fetch gave %+v", resp)
	}
	if _, err := os.Stat(ended); err != nil {
		t.Errorf("the driver had no time to end its browser: %v", err)
	}
}

// A driver that cannot be started asked no site, and the answer says so. One that starts and
// breaks off is told apart from one that answers, and from one that was stopped.
func TestExternalDriverThatGivesNoAnswer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fixtures are shell scripts")
	}
	freshPacer(t)
	c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) { return textResponse(404, "text/plain", ""), nil })
	clientPrecheck(t, c)
	run := func(ctx context.Context, script string) error {
		t.Helper()
		drv := filepath.Join(t.TempDir(), "tided-driver-gatedemo")
		if err := os.WriteFile(drv, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TIDED_DRIVER_GATEDEMO", drv)
		_, err := RunWorker(ctx, "", WorkerRequest{Source: "https://example.org/open", Shape: "page", Driver: "gatedemo"})
		if err == nil {
			t.Fatalf("%q was taken for an answer", script)
		}
		return err
	}
	for name, script := range map[string]string{
		"its interpreter is missing": "#!/absent/interpreter\n",
		"it is no program":           "\x00not a program\n",
	} {
		class, reason, _, _ := ClassifyError(run(context.Background(), script))
		if class != OutcomeFailedConfig || reason != ReasonDriverMissing {
			t.Errorf("%s: %s %s, want %s %s", name, class, reason, OutcomeFailedConfig, ReasonDriverMissing)
		}
	}
	for name, script := range map[string]string{
		"it breaks off":               "#!/bin/sh\ncat >/dev/null\necho 'out of luck' >&2\nexit 134\n",
		"it says nothing":             "#!/bin/sh\ncat >/dev/null\n",
		"what it says cannot be read": "#!/bin/sh\ncat >/dev/null\necho hello\n",
	} {
		if err := run(context.Background(), script); !errors.Is(err, ErrNoAnswer) {
			t.Errorf("%s: %v, want it to be ErrNoAnswer", name, err)
		}
	}
	if err := run(context.Background(), "#!/bin/sh\ncat >/dev/null\necho '{\"error\":\"the page did not load\"}'\n"); errors.Is(err, ErrNoAnswer) {
		t.Errorf("a driver that answered with an error was called one without an answer: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := run(ctx, "#!/bin/sh\nexec sleep 20\n"); errors.Is(err, ErrNoAnswer) {
		t.Errorf("a driver that was stopped was called one that broke off: %v", err)
	}
}
