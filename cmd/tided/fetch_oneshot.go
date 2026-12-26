package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/store"
)

func hasURLArg(args []string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, "http://") || strings.HasPrefix(a, "https://") {
			return true
		}
	}
	return false
}

func runFetchOneShot(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	fs.SetOutput(stderr)

	shape := fs.String("shape", "", "output shape: page (default), raw, json, feed, links, or components")
	driver := fs.String("driver", "", "fetch driver: http, chrome, cdp, playwright, or external slug")
	render := fs.Bool("render", false, "render JavaScript via built-in Chrome/Chromium")
	renderWait := fs.String("render-wait", "", "bounded JS settle wait duration (0s..60s)")
	capture := fs.String("capture", "", "capture mode: snapshot (default), package, or screenshot")
	toolsFlag := fs.String("tools", "", "comma-separated tools: screenshot, redirect_trace")
	parsersFlag := fs.String("parsers", "", "comma-separated HTML5 parsers for shape=components or capture=package")
	readerName := fs.String("reader", "", "reader slug (csv, json-select, pdf, ...)")
	headerEnvFlag := fs.String("header-env", "", "comma-separated Header=ENV_VAR auth mappings resolved at fetch time (R-38)")
	maxBytes := fs.Int("max-bytes", fetch.MaxBytes, "maximum bytes per fetch")
	screenshotOut := fs.String("screenshot-out", "", "write captured PNG snapshot directly to this file path")
	outPath := fs.String("out", "", "write primary output to file (or package artifacts to directory)")
	viewport := fs.String("viewport", "", "browser viewport W,H for screenshot/CDP/Playwright drivers (default 1440,900)")
	fullPage := fs.Bool("full-page", false, "capture full scrollable page PNG when supported by the driver (sets TIDED_FULL_PAGE=1)")
	waitSelector := fs.String("wait-selector", "", "CSS selector to wait for before capture when supported by the driver")
	asJSON := fs.Bool("json", false, "emit the typed result (outcome, status, reason, next, files) as JSON on stdout")
	auto := fs.Bool("auto", false, "fetch over HTTP, then let the escalation policy choose one next step (browser driver, probe)")
	graphPath := fs.String("graph", "", "graphula/v1 escalation graph for -auto (default: the graph compiled into tided)")

	// Allow flags either before or after the URL positional argument.
	var targetURL string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if targetURL == "" && (strings.HasPrefix(a, "http://") || strings.HasPrefix(a, "https://")) {
			targetURL = a
			continue
		}
		flagArgs = append(flagArgs, a)
	}
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	if targetURL == "" && fs.NArg() > 0 {
		targetURL = fs.Arg(0)
	}
	if targetURL == "" {
		return fmt.Errorf("fetch requires a URL or store flags")
	}

	shapeExplicit := false
	captureExplicit := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "shape":
			shapeExplicit = true
		case "capture":
			captureExplicit = true
		}
	})

	effShape := strings.TrimSpace(*shape)
	if effShape == "" {
		effShape = "page"
	}
	effCapture := strings.TrimSpace(*capture)
	var tools []string
	if strings.TrimSpace(*toolsFlag) != "" {
		for _, t := range strings.Split(*toolsFlag, ",") {
			if t = strings.TrimSpace(t); t != "" {
				tools = append(tools, t)
			}
		}
	}
	var parsers []string
	if strings.TrimSpace(*parsersFlag) != "" {
		for _, p := range strings.Split(*parsersFlag, ",") {
			if p = strings.TrimSpace(p); p != "" {
				parsers = append(parsers, p)
			}
		}
	}

	// Ergonomic PNG snapshot defaults when -screenshot-out is supplied.
	if strings.TrimSpace(*screenshotOut) != "" {
		if !captureExplicit && !shapeExplicit && len(tools) == 0 && strings.TrimSpace(*readerName) == "" {
			effCapture = fetch.CaptureScreenshot
		} else if effCapture != fetch.CaptureScreenshot && !fetch.HasTool(tools, fetch.ToolScreenshot) {
			tools = append(tools, fetch.ToolScreenshot)
		}
	}

	var waitMS int
	if strings.TrimSpace(*renderWait) != "" {
		d, err := fetch.ValidateRenderWait(*renderWait)
		if err != nil {
			return err
		}
		waitMS = int(d / time.Millisecond)
	}

	// Pass optional non-secret driver view settings via scoped env vars (restored on exit).
	var restores []func()
	setScopedEnv := func(k, v string) {
		if v == "" {
			return
		}
		old, had := os.LookupEnv(k)
		_ = os.Setenv(k, v)
		restores = append(restores, func() {
			if had {
				_ = os.Setenv(k, old)
			} else {
				_ = os.Unsetenv(k)
			}
		})
	}
	defer func() {
		for i := len(restores) - 1; i >= 0; i-- {
			restores[i]()
		}
	}()
	if v := strings.TrimSpace(*viewport); v != "" {
		setScopedEnv("TIDED_VIEWPORT", v)
	}
	if *fullPage {
		setScopedEnv("TIDED_FULL_PAGE", "1")
	}
	if v := strings.TrimSpace(*waitSelector); v != "" {
		setScopedEnv("TIDED_WAIT_SELECTOR", v)
	}

	var resolvedHeaders map[string]string
	if strings.TrimSpace(*headerEnvFlag) != "" {
		hm, herr := parseHeaderEnvFlag(*headerEnvFlag)
		if herr != nil {
			return herr
		}
		resolvedHeaders, herr = fetch.ResolveHeadersEnv(hm)
		if herr != nil {
			return herr
		}
	}

	req := fetch.WorkerRequest{
		Source:       targetURL,
		Shape:        effShape,
		MaxBytes:     *maxBytes,
		Parsers:      parsers,
		Driver:       strings.TrimSpace(*driver),
		RenderWaitMS: waitMS,
		Capture:      effCapture,
		Tools:        tools,
		Render:       *render,
		Reader:       strings.TrimSpace(*readerName),
		Headers:      resolvedHeaders,
	}

	var result fetchResult
	var runErr error
	if *auto {
		if req.Driver != "" || req.Render || effCapture != "" || len(tools) > 0 || req.Reader != "" || strings.TrimSpace(*screenshotOut) != "" {
			return fmt.Errorf("-auto chooses the driver itself: use it without -driver, -render, -capture, -tools, -reader or -screenshot-out")
		}
		result, runErr = runFetchAuto(context.Background(), req, strings.TrimSpace(*graphPath))
		if result.Outcome == "" && runErr != nil {
			return runErr
		}
		if !*asJSON {
			printHops(stderr, result.Hops)
		}
	} else {
		if strings.TrimSpace(*graphPath) != "" {
			return fmt.Errorf("-graph applies to -auto")
		}
		workerResp, werr := runFetchWorker(context.Background(), req)
		result, runErr = resultForSingleFetch(req, workerResp, werr), werr
	}
	if runErr != nil {
		// A failed fetch still answers as data: the typed object on stdout with -json, one typed
		// line on stderr otherwise. The exit status stays non-zero.
		if *asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetEscapeHTML(false)
			enc.SetIndent("", "  ")
			if eerr := enc.Encode(result); eerr != nil {
				return eerr
			}
		} else {
			fmt.Fprintln(stderr, "fetch:", typedLine(result))
		}
		return runErr
	}
	resp := result.WorkerResponse
	if !*asJSON && result.Next != "done" {
		fmt.Fprintln(stderr, "fetch:", typedLine(result))
	}
	if !*asJSON && resp.RobotsPolicy != "" {
		// The text about to be written was fetched with a robots.txt check skipped (DR-011). With
		// -json the same mark is the robots_policy field of the result.
		fmt.Fprintln(stderr, "fetch: robots_policy="+resp.RobotsPolicy)
	}

	// Write PNG file if requested via -screenshot-out.
	if shotPath := strings.TrimSpace(*screenshotOut); shotPath != "" {
		var pngBytes []byte
		for _, f := range resp.Files {
			if f.Path == "screenshot.png" || f.MIMEType == "image/png" {
				pngBytes = f.Content
				break
			}
		}
		if len(pngBytes) == 0 {
			return fmt.Errorf("no PNG screenshot returned by driver %q", req.Driver)
		}
		if err := os.MkdirAll(filepath.Dir(shotPath), 0o755); err != nil {
			return fmt.Errorf("create screenshot directory: %w", err)
		}
		if err := os.WriteFile(shotPath, pngBytes, 0o644); err != nil {
			return fmt.Errorf("write screenshot: %w", err)
		}
		sum := sha256.Sum256(pngBytes)
		fmt.Fprintf(stderr, "saved screenshot.png (%d bytes, sha256=%s) -> %s\n", len(pngBytes), hex.EncodeToString(sum[:8]), shotPath)
	}

	// Write full bundle or primary output if -out is supplied.
	if dst := strings.TrimSpace(*outPath); dst != "" {
		if effCapture == fetch.CapturePackage {
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return fmt.Errorf("create output directory: %w", err)
			}
			for _, f := range resp.Files {
				clean := filepath.Clean(f.Path)
				if clean == "." || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
					continue
				}
				p := filepath.Join(dst, clean)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(p, f.Content, 0o644); err != nil {
					return err
				}
			}
			fmt.Fprintf(stderr, "wrote %d bundle files -> %s\n", len(resp.Files), dst)
		} else {
			var targetFile *fetch.WorkerFile
			for i := range resp.Files {
				f := &resp.Files[i]
				if effCapture == fetch.CaptureScreenshot && (f.Path == "screenshot.png" || f.MIMEType == "image/png") {
					targetFile = f
					break
				}
				if f.Path == store.Path {
					targetFile = f
				}
			}
			if targetFile == nil && len(resp.Files) > 0 {
				targetFile = &resp.Files[0]
			}
			if targetFile != nil {
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(dst, targetFile.Content, 0o644); err != nil {
					return err
				}
				fmt.Fprintf(stderr, "wrote %s (%d bytes) -> %s\n", targetFile.Path, len(targetFile.Content), dst)
			}
		}
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		return enc.Encode(result)
	}

	// Default stdout: emit index text/JSON (unless user only asked for a standalone screenshot file).
	if effCapture == fetch.CaptureScreenshot && (strings.TrimSpace(*screenshotOut) != "" || strings.TrimSpace(*outPath) != "") {
		for _, f := range resp.Files {
			if f.Path == store.Path {
				_, _ = stdout.Write(f.Content)
				return nil
			}
		}
		return nil
	}
	for _, f := range resp.Files {
		if f.Path == store.Path {
			_, _ = stdout.Write(f.Content)
			return nil
		}
	}
	if len(resp.Files) > 0 {
		_, _ = stdout.Write(resp.Files[0].Content)
	}
	return nil
}

func parseHeaderEnvFlag(raw string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("header-env %q: want Header=ENV_VAR", part)
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	if err := fetch.ValidateHeadersEnv(out); err != nil {
		return nil, err
	}
	return out, nil
}
