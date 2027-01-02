package fetch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/netguard"
	"github.com/tided-io/tided/internal/pagecomp"
	"github.com/tided-io/tided/internal/reader"
	"github.com/tided-io/tided/internal/store"
	"github.com/tided-io/tided/internal/webdate"
)

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if rem := l.max - l.buf.Len(); rem > 0 {
		if len(p) > rem {
			l.buf.Write(p[:rem])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string { return l.buf.String() }

// WorkerRequest is the minimal single-module fetch task passed to the isolated fetch-worker subprocess.
// It carries zero store paths, zero project identifiers, and zero data from other modules (R-17).
type WorkerRequest struct {
	Source         string            `json:"source"`
	Shape          string            `json:"shape"`
	MaxBytes       int               `json:"max_bytes,omitempty"`
	HostIntervalMS int64             `json:"host_interval_ms,omitempty"`
	MaxConcurrent  int               `json:"max_concurrent,omitempty"`
	MaxPages       int               `json:"max_pages,omitempty"`
	Include        []string          `json:"include,omitempty"`
	Exclude        []string          `json:"exclude,omitempty"`
	Parsers        []string          `json:"parsers,omitempty"`
	Driver         string            `json:"driver,omitempty"`
	RenderWaitMS   int               `json:"render_wait_ms,omitempty"`
	WaitSelector   string            `json:"wait_selector,omitempty"`
	Capture        string            `json:"capture,omitempty"`
	Tools          []string          `json:"tools,omitempty"`
	Render         bool              `json:"render,omitempty"`
	BrowserPath    string            `json:"browser_path,omitempty"`
	Reader         string            `json:"reader,omitempty"`
	ReaderBin      string            `json:"reader_bin,omitempty"`
	ReaderOptions  map[string]any    `json:"reader_options,omitempty"`
	KeepRaw        bool              `json:"keep_raw,omitempty"`
	ETag           string            `json:"etag,omitempty"`
	LastModified   string            `json:"last_modified,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`  // R-38 resolved per-fetch auth headers (stdin only, never persisted)
	Precheck       bool              `json:"precheck,omitempty"` // DR-011: answer the robots.txt verdict for Source without fetching it
	// PrecheckSources are further sources of Source's origin to answer in the same precheck, so a
	// driver started for several of them reads that origin's robots.txt once.
	PrecheckSources []string `json:"precheck_sources,omitempty"`
	// RedirectHosts, when set, is the host list (ParseHostList entries) every request of this
	// fetch must stay on: the source, each redirect target and each robots.txt lookup. Only the
	// built-in HTTP fetch can hold the rule, so a request that also names a browser, an external
	// driver or a replaced worker is refused before any process starts (DR-012 item 4).
	RedirectHosts []string `json:"redirect_hosts,omitempty"`
}

// WorkerFile is one fetched and shaped file returned from the isolated worker subprocess.
type WorkerFile struct {
	Path     string `json:"path"`
	Content  []byte `json:"content"`
	MIMEType string `json:"mime_type"`
}

// WorkerResponse is returned as JSON on stdout by the isolated fetch-worker subprocess.
type WorkerResponse struct {
	Files           []WorkerFile   `json:"files,omitempty"`
	FinalURL        string         `json:"final_url,omitempty"`
	Title           string         `json:"title,omitempty"` // what an HTML page calls itself, on one line
	ContentType     string         `json:"content_type,omitempty"`
	RawBytes        int            `json:"raw_bytes,omitempty"`
	NotModified     bool           `json:"not_modified,omitempty"`
	ETag            string         `json:"etag,omitempty"`
	LastModified    string         `json:"last_modified,omitempty"`
	SourceAsOf      string         `json:"source_as_of,omitempty"`
	SourceAsOfBasis string         `json:"source_as_of_basis,omitempty"`
	ReaderTruncated bool           `json:"reader_truncated,omitempty"`
	Outcome         string         `json:"outcome,omitempty"`        // typed result (docs/design/typed-fetch-results.md)
	Status          int            `json:"status,omitempty"`         // HTTP status of the final response, when observed
	Reason          string         `json:"reason,omitempty"`         // closed reason vocabulary; empty for fetched/unchanged
	RetryAfterS     int            `json:"retry_after_s,omitempty"`  // seconds from Retry-After on 429/503
	Signals         *Signals       `json:"signals,omitempty"`        // structural counts for a single-document response
	RobotsPolicy    string         `json:"robots_policy,omitempty"`  // DR-011: "operator_opt_out" when a robots.txt check was skipped
	CrawlDelayMS    int64          `json:"crawl_delay_ms,omitempty"` // robots.txt Crawl-delay in force for the source origin
	Robots          *RobotsVerdict `json:"robots,omitempty"`         // DR-011: precheck verdict
	// RobotsAll holds one verdict per source of a precheck that carried PrecheckSources, in the
	// order Source, PrecheckSources.
	RobotsAll []RobotsVerdict `json:"robots_all,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// ToStoreFiles converts worker files into store.File slices for atomic storage by the daemon.
func (r WorkerResponse) ToStoreFiles() []store.File {
	out := make([]store.File, 0, len(r.Files))
	for _, f := range r.Files {
		out = append(out, store.File{Path: f.Path, Content: f.Content, MIMEType: f.MIMEType})
	}
	return out
}

// StoreMeta returns what the keeper stores beside the files of a response, and after a 304 beside
// those it has: the validators, the robots policy and the date the source gives.
func (r WorkerResponse) StoreMeta() store.PutMeta {
	meta := store.PutMeta{ETag: r.ETag, LastModified: r.LastModified, RobotsPolicy: r.RobotsPolicy}
	if t, err := time.Parse(time.RFC3339, r.SourceAsOf); err == nil {
		meta.SourceAsOf, meta.SourceAsOfBasis = t.UTC(), r.SourceAsOfBasis
	}
	return meta
}

// ExecuteWorker performs a single fetch task inside the isolated worker process using a fresh
// polite Client that applies the operator opt-out. An invalid opt-out value fails the request
// before anything is fetched.
func ExecuteWorker(ctx context.Context, req WorkerRequest) WorkerResponse {
	c, err := NewWorkerClient()
	if err != nil {
		return failResponse(err)
	}
	return ExecuteWorkerWithClient(ctx, c, req)
}

// ExecuteWorkerWithClient executes a worker request against a supplied Client without mutating
// shared client fields, so it is safe to call concurrently from a pooled fetch-worker process.
// A nil Client selects a robots.txt-enforcing one.
func ExecuteWorkerWithClient(ctx context.Context, c *Client, req WorkerRequest) WorkerResponse {
	if c == nil {
		c = NewClient()
	}
	ctx, audit := withFetchAudit(ctx)
	var resp WorkerResponse
	if req.Precheck {
		resp = executePrecheck(ctx, c, req)
	} else {
		resp = executeWorkerRequest(ctx, c, req)
	}
	if audit.robotsSkipped.Load() {
		resp.RobotsPolicy = RobotsPolicyOptOut
	}
	resp.CrawlDelayMS = audit.crawlDelayMS.Load()
	return resp
}

// workerShapes are the shapes a fetch worker produces. A folder and a news module are read by
// other code and never reach a worker.
var workerShapes = map[string]bool{"": true, "page": true, "pages": true, "raw": true, "json": true, "feed": true, "links": true, "components": true}

// validateRequest refuses, before anything is requested, an option the worker cannot honour: a
// shape, a driver or reader name, a capture mode, a tool or a parser module it does not have. The
// refusal is failed_config / invalid_request, so a caller reads it as something to correct and
// not as something to retry. The keeper runs it before it starts a worker and the worker runs it
// again on what it was handed.
func validateRequest(req WorkerRequest) error {
	if req.Precheck {
		return nil
	}
	if !workerShapes[req.Shape] {
		return failedConfig(ReasonInvalidRequest, fmt.Errorf("shape %q: want page, pages, raw, json, feed, links or components", req.Shape))
	}
	if err := ValidateDriver(req.Driver); err != nil {
		return failedConfig(ReasonInvalidRequest, err)
	}
	if err := ValidateCapture(req.Capture); err != nil {
		return failedConfig(ReasonInvalidRequest, err)
	}
	if err := reader.ValidateSlug(req.Reader); err != nil {
		return failedConfig(ReasonInvalidRequest, err)
	}
	if req.Reader != "" && IsExternalDriver(req.Driver) {
		return failedConfig(ReasonInvalidRequest, fmt.Errorf("reader %q cannot be combined with external driver %q", req.Reader, req.Driver))
	}
	if _, err := ValidateTools(req.Tools); err != nil {
		return failedConfig(ReasonInvalidRequest, err)
	}
	if len(req.Parsers) > 0 {
		if _, err := pagecomp.ParseModuleSelection(req.Parsers); err != nil {
			return failedConfig(ReasonInvalidRequest, err)
		}
	}
	return nil
}

// preflight is what the keeper checks before it starts any worker for req: the operator's
// opt-out list parses, the request names only what a worker has, and an external reader is
// installed. What is wrong here is wrong on this machine or in this request, so it is a config
// failure, typed here because no worker has run yet to type it.
func preflight(req WorkerRequest) (WorkerRequest, error) {
	if _, err := RobotsOptOutFromEnv(); err != nil {
		return req, failedConfig(ReasonInvalidRequest, err)
	}
	if err := validateRequest(req); err != nil {
		return req, err
	}
	if reader.IsExternal(req.Reader) && strings.TrimSpace(req.ReaderBin) == "" {
		rbin, err := reader.ResolveExternal(req.Reader)
		if err != nil {
			// A reader that is not installed. No other driver reads the file without it, so this
			// is not driver_unavailable, which a kept module answers with its fallback driver.
			return req, failedConfig(ReasonInvalidRequest, err)
		}
		req.ReaderBin = rbin
	}
	return req, nil
}

func executeWorkerRequest(ctx context.Context, c *Client, req WorkerRequest) WorkerResponse {
	if err := validateRequest(req); err != nil {
		return failResponse(err)
	}
	if req.HostIntervalMS > 0 {
		ctx = withMinInterval(ctx, time.Duration(req.HostIntervalMS)*time.Millisecond)
	}
	if req.MaxConcurrent > 0 {
		ctx = withMaxConcurrent(ctx, req.MaxConcurrent)
	}
	if len(req.Headers) > 0 {
		if err := validateResolvedHeaders(req.Headers); err != nil {
			return failResponse(failedConfig(ReasonInvalidRequest, err))
		}
		ctx = withRequestHeaders(ctx, req.Headers)
	}
	if len(req.RedirectHosts) > 0 {
		list, err := redirectHostList(req)
		if err != nil {
			return failResponse(err)
		}
		ctx = withRedirectHosts(ctx, list)
	}
	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = MaxBytes
	}

	tools, err := ValidateTools(req.Tools)
	if err != nil {
		return failResponse(failedConfig(ReasonInvalidRequest, err))
	}

	captureMode := strings.TrimSpace(req.Capture)
	if captureMode == "" {
		captureMode = CaptureSnapshot
	}
	if req.Shape == "pages" && (captureMode != CaptureSnapshot || len(tools) > 0) {
		return configFailure(ReasonInvalidRequest, "shape=pages supports capture=snapshot without single-page tools")
	}
	if req.Reader != "" {
		if req.Shape == "pages" {
			return configFailure(ReasonInvalidRequest, fmt.Sprintf("reader %q applies only to single-resource HTTP shapes", req.Reader))
		}
		if captureMode == CapturePackage || captureMode == CaptureScreenshot {
			return configFailure(ReasonInvalidRequest, fmt.Sprintf("reader %q cannot be combined with capture=%s", req.Reader, captureMode))
		}
		if IsExternalDriver(req.Driver) {
			return configFailure(ReasonInvalidRequest, fmt.Sprintf("reader %q cannot be combined with external driver %q", req.Reader, req.Driver))
		}
	}
	useRender := req.Render || strings.EqualFold(strings.TrimSpace(req.Driver), "chrome")

	vp := strings.TrimSpace(os.Getenv("TIDED_VIEWPORT"))
	if vp == "" {
		vp = DefaultScreenshotViewport
	}

	if captureMode == CaptureScreenshot {
		pngBytes, finalURL, err := c.FetchScreenshot(ctx, req.Source, maxBytes, req.BrowserPath, req.RenderWaitMS, vp)
		if err != nil {
			return failResponse(err)
		}
		files, err := BuildCaptureScreenshot(pngBytes, finalURL, vp, req.RenderWaitMS, req.Driver)
		if err != nil {
			return failResponse(err)
		}
		return WorkerResponse{
			Files:       files,
			FinalURL:    finalURL,
			ContentType: "application/json",
			RawBytes:    len(pngBytes),
			Outcome:     OutcomeFetched,
		}
	}

	if req.Shape == "pages" {
		files, maxRawBytes, err := c.crawlPagesWithStats(withInstantRefresh(ctx), req.Source, PagesOptions{
			MaxBytes:    maxBytes,
			MaxPages:    req.MaxPages,
			Include:     req.Include,
			Exclude:     req.Exclude,
			Render:      useRender,
			BrowserPath: req.BrowserPath,
		})
		if err != nil {
			return failResponse(err)
		}
		wf := make([]WorkerFile, 0, len(files))
		for _, f := range files {
			wf = append(wf, WorkerFile{Path: f.Path, Content: f.Content, MIMEType: f.MIMEType})
		}
		return WorkerResponse{Files: wf, FinalURL: req.Source, ContentType: "text/plain", RawBytes: maxRawBytes, Outcome: OutcomeFetched}
	}

	needTrace := HasTool(tools, ToolRedirectTrace)
	needShot := HasTool(tools, ToolScreenshot)

	// body is the response as it came. text is the same document in UTF-8 and from the encoding it
	// was read in, "" when the two are one.
	var body, text, shotBytes []byte
	var ct, from, finalURL, etag, lastModified string
	var httpStatus int
	var trace *RedirectTrace
	var asOf time.Time // the date the source gives the document, and the basis of it
	var basis string
	if useRender {
		targetURL := req.Source
		if needTrace {
			trRes, trErr := c.FetchConditionalWithOptions(ctx, req.Source, maxBytes, "", "", true)
			if trErr != nil {
				return failResponse(trErr)
			}
			trace = trRes.RedirectTrace
			httpStatus = trRes.StatusCode
			if trRes.FinalURL != "" {
				targetURL = trRes.FinalURL
			}
		}
		if needShot {
			ct = "text/html"
			body, shotBytes, finalURL, err = c.FetchRenderedWithScreenshot(ctx, targetURL, maxBytes, req.BrowserPath, req.RenderWaitMS, vp)
		} else {
			body, ct, finalURL, err = c.FetchRenderedWithWait(ctx, targetURL, maxBytes, req.BrowserPath, req.RenderWaitMS)
		}
		if err != nil {
			return failResponse(err)
		}
		text = body // a browser hands over what it has read
		if trace != nil && (ct == "" || strings.Contains(ct, "html")) {
			trace.MetaRefreshTargets, trace.JSRedirectIndicators = InspectHTMLRedirects(body, finalURL)
		}
	} else {
		docCtx := ctx
		if captureMode == CaptureSnapshot && PageLikeShape(req.Shape) {
			// The fetch reads a page, so an instant HTML refresh is followed like a redirect.
			// Every other shape and capture=package keep the response the address returned.
			docCtx = withInstantRefresh(ctx)
		}
		var res FetchResult
		res, err = c.FetchConditionalWithOptions(docCtx, req.Source, maxBytes, req.ETag, req.LastModified, needTrace)
		if err != nil {
			return failResponse(err)
		}
		text, from = res.Text()
		asOf, basis = res.sourceDate(req.Shape, text)
		if res.NotModified {
			return WorkerResponse{
				FinalURL:        res.FinalURL,
				NotModified:     true,
				ETag:            res.ETag,
				LastModified:    res.LastModified,
				SourceAsOf:      dateText(asOf),
				SourceAsOfBasis: basis,
				Outcome:         OutcomeUnchanged,
				Status:          http.StatusNotModified,
			}
		}
		body, ct, finalURL, etag, lastModified = res.Body, res.ContentType, res.FinalURL, res.ETag, res.LastModified
		httpStatus = res.StatusCode
		trace = res.RedirectTrace
	}

	if needShot && !useRender {
		shotBytes, _, err = c.FetchScreenshot(ctx, finalURL, maxBytes, req.BrowserPath, req.RenderWaitMS, vp)
		if err != nil {
			return failResponse(err)
		}
	}

	if captureMode == CapturePackage {
		files, err := BuildCapturePackage(ctx, PackageBuildInput{
			RawBody:      body,
			Text:         text,
			Charset:      from,
			ContentType:  ct,
			FinalURL:     finalURL,
			HTTPStatus:   httpStatus,
			Rendered:     useRender,
			RenderWaitMS: req.RenderWaitMS,
			Driver:       req.Driver,
			Parsers:      req.Parsers,
			Tools:        tools,
			Trace:        trace,
			Screenshot:   shotBytes,
		})
		if err != nil {
			return failResponse(err)
		}
		return WorkerResponse{
			Files:           files,
			FinalURL:        finalURL,
			ContentType:     "application/json",
			RawBytes:        len(body),
			ETag:            etag,
			LastModified:    lastModified,
			SourceAsOf:      dateText(asOf),
			SourceAsOfBasis: basis,
			Outcome:         OutcomeFetched,
			Status:          httpStatus,
			Title:           pageTitle(ct, text),
			Signals:         observe(text, ct),
		}
	}

	if strings.TrimSpace(req.Reader) != "" {
		// The readers in the keeper read text. One outside it reads the file itself.
		in := text
		if reader.IsExternal(req.Reader) {
			in = body
		}
		rOut, rErr := reader.Dispatch(ctx, req.Reader, req.ReaderBin, reader.Input{
			Bytes:    in,
			MIMEType: ct,
			URL:      finalURL,
			MaxBytes: maxBytes,
			MaxPages: req.MaxPages,
			Options:  req.ReaderOptions,
		})
		if rErr != nil {
			return failResponse(rErr)
		}
		files := []WorkerFile{{Path: store.Path, Content: rOut.Text, MIMEType: rOut.MIMEType}}
		if req.KeepRaw {
			rawMIME := ct
			if rawMIME == "" {
				rawMIME = "application/octet-stream"
			}
			files = append(files, WorkerFile{Path: "raw", Content: body, MIMEType: rawMIME})
		}
		if trace != nil {
			traceJSON, err := trace.MarshalCanonical()
			if err != nil {
				return failResponse(err)
			}
			files = append(files, WorkerFile{Path: "redirects.json", Content: traceJSON, MIMEType: "application/json"})
		}
		if len(shotBytes) > 0 {
			files = append(files, WorkerFile{Path: "screenshot.png", Content: shotBytes, MIMEType: "image/png"})
		}
		// What a file says about itself comes before the header it was sent with.
		if t, err := time.Parse(time.RFC3339, rOut.SourceAsOf); err == nil && webdate.Plausible(t, c.now()) {
			asOf, basis = t, webdate.ReaderMeta
		}
		resp := WorkerResponse{
			Files:           files,
			FinalURL:        finalURL,
			ContentType:     rOut.MIMEType,
			RawBytes:        len(body),
			ETag:            etag,
			LastModified:    lastModified,
			SourceAsOf:      dateText(asOf),
			SourceAsOfBasis: basis,
			ReaderTruncated: rOut.Truncated,
			Status:          httpStatus,
			Signals:         &Signals{SourceContentType: normalizeMediaType(ct)},
		}
		assess(&resp, "reader", useRender, len(bytes.TrimSpace(rOut.Text)))
		return resp
	}

	if req.Shape == "raw" {
		text = body
	}
	content, mime, err := ShapeWithContext(ctx, req.Shape, text, from, ct, finalURL, useRender, req.Parsers)
	if err != nil {
		return failResponse(err)
	}
	files := []WorkerFile{{Path: store.Path, Content: content, MIMEType: mime}}
	if trace != nil {
		traceJSON, err := trace.MarshalCanonical()
		if err != nil {
			return failResponse(err)
		}
		files = append(files, WorkerFile{Path: "redirects.json", Content: traceJSON, MIMEType: "application/json"})
	}
	if len(shotBytes) > 0 {
		files = append(files, WorkerFile{Path: "screenshot.png", Content: shotBytes, MIMEType: "image/png"})
	}
	resp := WorkerResponse{
		Files:           files,
		FinalURL:        finalURL,
		ContentType:     mime,
		RawBytes:        len(body),
		ETag:            etag,
		LastModified:    lastModified,
		SourceAsOf:      dateText(asOf),
		SourceAsOfBasis: basis,
		Status:          httpStatus,
		Title:           pageTitle(ct, text),
		Signals:         observe(text, ct),
	}
	assess(&resp, req.Shape, useRender, len(bytes.TrimSpace(content)))
	return resp
}

// dateText writes a source date for the wire, "" when there is none.
func dateText(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// sanitizedWorkerEnv builds a minimal child environment that omits $TIDED_HOME, $HOME, and any
// store credentials or sibling module configuration (R-17).
func sanitizedWorkerEnv(tmpDir string) []string {
	allow := []string{
		"PATH",
		"SSL_CERT_FILE",
		"SSL_CERT_DIR",
		"HTTP_PROXY",
		"HTTPS_PROXY",
		"NO_PROXY",
		"http_proxy",
		"https_proxy",
		"no_proxy",
		"TIDED_BROWSER",
		"TIDED_ALLOW_LOOPBACK",
		RobotsOptOutEnv,
		"TIDED_VIEWPORT",
		"TIDED_FULL_PAGE",
		"TIDED_WAIT_SELECTOR",
		"TIDED_CDP_URL",
		"PLAYWRIGHT_BROWSERS_PATH",
		"NODE_PATH",
		"SYSTEMROOT",
		"WINDIR",
	}
	env := make([]string, 0, len(allow)+3)
	env = append(env, "TMPDIR="+tmpDir, "TEMP="+tmpDir, "TMP="+tmpDir)
	for _, k := range allow {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// RunWorker executes one fetch task inside an isolated `fetch-worker` child process.
// If the worker crashes, exits non-zero, times out, or emits invalid JSON, RunWorker returns an
// error without affecting the caller process or any store state (R-17). When the request resolves
// to an external driver, the keeper-side gate runs first: robots.txt and per-origin pacing are
// enforced here, so no driver binary can skip them (DR-011).
func RunWorker(ctx context.Context, workerBin string, req WorkerRequest) (WorkerResponse, error) {
	return runWorkerGated(ctx, workerBin, req, runBuiltinPrecheck)
}

// holdDriverResponse reads what an external driver returned as a claim to check, never as a fact
// to store. A response that says the fetch succeeded is kept only when it carries a file and no
// HTTP status that says otherwise: a status of 400 or more is that failure, whatever outcome the
// driver wrote beside it, and a success with no file is a failure of the driver. Out-of-range
// numbers are dropped. A stored version is therefore never replaced by an error page or by nothing.
func holdDriverResponse(req WorkerRequest, resp WorkerResponse, err error) (WorkerResponse, error) {
	if resp.Status < 0 || resp.Status > 999 {
		resp.Status = 0
	}
	if resp.RetryAfterS < 0 {
		resp.RetryAfterS = 0
	}
	if resp.RetryAfterS > maxRetryAfterS {
		resp.RetryAfterS = maxRetryAfterS
	}
	resp.Title = cleanTitle(resp.Title)
	if err != nil {
		return resp, err
	}
	fail := func(ferr error) (WorkerResponse, error) {
		f := failResponse(ferr)
		f.FinalURL = resp.FinalURL
		return f, ferr
	}
	if resp.Status >= 400 {
		fe := statusError(resp.Status, nil, time.Now(), fmt.Errorf("%s: driver %s reported status %d", req.Source, req.Driver, resp.Status))
		if typed, ok := fe.(*FetchError); ok && typed.RetryAfterS == 0 {
			typed.RetryAfterS = resp.RetryAfterS
		}
		return fail(fe)
	}
	if len(resp.Files) == 0 {
		return fail(failed(OutcomeFailedRetryable, ReasonUnclassified, resp.Status, fmt.Errorf("%s: driver %s returned no file", req.Source, req.Driver)))
	}
	return resp, nil
}

// runWorkerGated is RunWorker with the precheck runner chosen by the caller: a single-shot child
// by default, the warm pool when a WorkerPool dispatches the request.
func runWorkerGated(ctx context.Context, workerBin string, req WorkerRequest, precheck Precheck) (WorkerResponse, error) {
	req, err := preflight(req)
	if err != nil {
		return WorkerResponse{}, err
	}
	if len(req.RedirectHosts) > 0 {
		if _, err := redirectHostList(req); err != nil {
			return WorkerResponse{}, err
		}
		if workerBin != "" || strings.TrimSpace(os.Getenv("TIDED_WORKER_BIN")) != "" {
			return WorkerResponse{}, failedConfig(ReasonInvalidRequest, errors.New("redirect_hosts is held by the built-in fetch worker: a replaced worker cannot be given it"))
		}
	}
	// The gate runs for every binary that is not the keeper's own worker: an external driver,
	// whoever supplied its path, and a worker put in place of the built-in one through
	// TIDED_WORKER_BIN. Neither can be relied on to check robots.txt, so the keeper does.
	external := IsExternalDriver(req.Driver)
	replaced := false
	if workerBin == "" {
		switch override := strings.TrimSpace(os.Getenv("TIDED_WORKER_BIN")); {
		case external:
			resolved, err := ResolveExternalDriver(req.Driver)
			if err != nil {
				return WorkerResponse{}, err
			}
			workerBin = resolved
		case override != "":
			workerBin = override
			replaced = true
		default:
			self, err := os.Executable()
			if err != nil {
				return WorkerResponse{}, fmt.Errorf("resolve worker binary: %w", err)
			}
			workerBin = self
		}
	}
	if !external && !replaced {
		return runWorkerProcess(ctx, workerBin, req)
	}
	release, check, err := gateExternalSource(ctx, req.Source, req.HostIntervalMS, req.MaxConcurrent, precheck)
	if err != nil {
		return WorkerResponse{}, err
	}
	defer release()
	// The driver is given the URL the keeper checked, never the string it was handed.
	req.Source = check.URL
	resp, err := runWorkerProcess(ctx, workerBin, req)
	if external {
		if start := (startError{}); errors.As(err, &start) {
			err = failedConfig(ReasonDriverMissing, err)
		}
		resp, err = holdDriverResponse(req, resp, err)
		// The robots facts belong to the keeper: whatever a driver put there is replaced.
		resp.RobotsPolicy = check.Policy
		resp.Robots, resp.RobotsAll = nil, nil
		resp.CrawlDelayMS = check.CrawlDelay.Milliseconds()
		return resp, err
	}
	// A replaced worker speaks the built-in worker's contract and may report a check it skipped
	// itself (a redirect to an opted-out host). Its mark is kept, the keeper's mark is added, and
	// any other value is dropped.
	resp.Title = cleanTitle(resp.Title)
	if check.Policy != "" || resp.RobotsPolicy != RobotsPolicyOptOut {
		resp.RobotsPolicy = check.Policy
	}
	if ms := check.CrawlDelay.Milliseconds(); ms > resp.CrawlDelayMS {
		resp.CrawlDelayMS = ms
	}
	return resp, err
}

// startError is a fetcher process or a browser that could not be started: nothing ran.
type startError struct{ error }

func (e startError) Unwrap() error { return e.error }

// ErrNoAnswer is what the error of a fetcher process says when the process ended by itself
// without an answer that is read: its output is no response, or its exit status is not zero.
// Whether it asked the site is not known.
var ErrNoAnswer = errors.New("the fetcher process gave no answer")

type noAnswerError struct{ error }

func (e noAnswerError) Unwrap() error        { return e.error }
func (e noAnswerError) Is(target error) bool { return target == ErrNoAnswer }

// runWorkerProcess starts workerBin as a `fetch-worker` child, feeds it one request on stdin and
// decodes one response from stdout under the output ceiling.
func runWorkerProcess(ctx context.Context, workerBin string, req WorkerRequest) (WorkerResponse, error) {
	if p, err := exec.LookPath(workerBin); err == nil {
		workerBin = p
	}
	if !filepath.IsAbs(workerBin) {
		if abs, err := filepath.Abs(workerBin); err == nil {
			workerBin = abs
		}
	}

	tmpDir, err := os.MkdirTemp("", "tided-fetch-worker-*")
	if err != nil {
		return WorkerResponse{}, fmt.Errorf("worker temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	inBytes, err := json.Marshal(req)
	if err != nil {
		return WorkerResponse{}, fmt.Errorf("encode worker request: %w", err)
	}

	timeout := 90 * time.Second
	if req.Shape == "pages" {
		timeout = 3 * time.Minute
	}
	if req.RenderWaitMS > 0 {
		extra := time.Duration(req.RenderWaitMS) * time.Millisecond
		if extra > MaxRenderWait {
			extra = MaxRenderWait
		}
		timeout += extra
	}
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(wctx, workerBin, "fetch-worker")
	cmd.Dir = tmpDir
	env := sanitizedWorkerEnv(tmpDir)
	if sel := strings.TrimSpace(req.WaitSelector); sel != "" {
		env = append(env, "TIDED_WAIT_SELECTOR="+sel)
	}
	cmd.Env = env
	cmd.Stdin = bytes.NewReader(inBytes)
	netguard.ConfigureSubprocess(cmd)
	if IsExternalDriver(req.Driver) {
		// Its browser may run outside its process group. The driver alone can end it there.
		netguard.AskToStop(cmd)
	}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return WorkerResponse{}, fmt.Errorf("worker stdout pipe: %w", err)
	}
	stderr := &limitedBuffer{max: 4 << 10}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return WorkerResponse{}, startError{fmt.Errorf("start fetcher process: %w", err)}
	}

	maxOut := int64(req.MaxBytes)
	if maxOut <= 0 {
		maxOut = MaxBytes
	}
	if req.Shape == "pages" {
		pages := req.MaxPages
		if pages <= 0 {
			pages = DefaultMaxPages
		}
		maxOut = maxOut * int64(pages)
		if maxOut > 128<<20 {
			maxOut = 128 << 20
		}
	} else if req.Capture == CapturePackage || len(req.Tools) > 0 || req.KeepRaw {
		maxOut = maxOut * 4
		if maxOut > 64<<20 {
			maxOut = 64 << 20
		}
	}
	// Base64 encoding of JSON []byte expands by ~4/3 plus framing overhead.
	readCap := (maxOut*2 + (4 << 20))
	outBytes, readErr := io.ReadAll(io.LimitReader(stdoutPipe, readCap+1))
	exceeded := int64(len(outBytes)) > readCap
	if exceeded {
		cancel()
		_ = stdoutPipe.Close()
	}
	waitErr := cmd.Wait()

	if exceeded {
		return WorkerResponse{}, errors.New("fetcher process exceeded output ceiling")
	}
	if readErr != nil {
		return WorkerResponse{}, fmt.Errorf("read fetcher process output: %w", readErr)
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 240 {
			msg = msg[:240]
		}
		crash := fmt.Errorf("fetcher process crashed: %w", waitErr)
		if msg != "" {
			crash = fmt.Errorf("fetcher process crashed (%v): %s", waitErr, msg)
		}
		if wctx.Err() != nil {
			return WorkerResponse{}, crash // it was stopped, and might have answered
		}
		return WorkerResponse{}, noAnswerError{crash}
	}

	var resp WorkerResponse
	if err := json.Unmarshal(outBytes, &resp); err != nil {
		return WorkerResponse{}, noAnswerError{fmt.Errorf("fetcher process returned malformed output: %w", err)}
	}
	resp = normalizeResponse(resp)
	if resp.Error != "" {
		return resp, ErrorFromResponse(resp)
	}
	if resp.NotModified && strings.TrimSpace(req.ETag) == "" && strings.TrimSpace(req.LastModified) == "" {
		return WorkerResponse{}, errors.New("fetcher process returned not_modified without conditional validator")
	}
	return resp, nil
}
