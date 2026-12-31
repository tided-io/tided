package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/policy"
	"github.com/tided-io/tided/internal/store"
)

// oneShotFlags are the flags of `tided fetch <url>`.
type oneShotFlags struct {
	shape, driver, renderWait, capture, tools, parsers, reader, headerEnv *string
	screenshotOut, out, viewport, waitSelector, graph                     *string
	render, fullPage, asJSON, auto                                        *bool
	maxBytes                                                              *int
}

func newOneShotFlags(stderr io.Writer) (*flag.FlagSet, *oneShotFlags) {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs, &oneShotFlags{
		shape:         fs.String("shape", "", "output shape: page (default), raw, json, feed, links, or components"),
		driver:        fs.String("driver", "", "fetch driver: http, chrome, cdp, playwright, or external slug"),
		render:        fs.Bool("render", false, "render JavaScript via built-in Chrome/Chromium"),
		renderWait:    fs.String("render-wait", "", "bounded JS settle wait duration (0s..60s)"),
		capture:       fs.String("capture", "", "capture mode: snapshot (default), package, or screenshot"),
		tools:         fs.String("tools", "", "comma-separated tools: screenshot, redirect_trace"),
		parsers:       fs.String("parsers", "", "comma-separated HTML5 parsers for shape=components or capture=package"),
		reader:        fs.String("reader", "", "reader slug (csv, json-select, pdf, ...)"),
		headerEnv:     fs.String("header-env", "", "comma-separated Header=ENV_VAR auth mappings resolved at fetch time (R-38)"),
		maxBytes:      fs.Int("max-bytes", fetch.MaxBytes, "maximum bytes per fetch"),
		screenshotOut: fs.String("screenshot-out", "", "write captured PNG snapshot directly to this file path"),
		out:           fs.String("out", "", "write primary output to file (or package artifacts to directory)"),
		viewport:      fs.String("viewport", "", "browser viewport W,H for screenshot/CDP/Playwright drivers (default 1440,900)"),
		fullPage:      fs.Bool("full-page", false, "capture full scrollable page PNG when supported by the driver (sets TIDED_FULL_PAGE=1)"),
		waitSelector:  fs.String("wait-selector", "", "CSS selector to wait for before capture; needs an external browser driver (-driver) or -auto"),
		asJSON:        fs.Bool("json", false, "emit the typed result (outcome, status, reason, next, files) as JSON on stdout"),
		auto:          fs.Bool("auto", false, "fetch over HTTP, once more after a short pause the source asks for, then let the escalation policy choose one next step (browser driver, probe)"),
		graph:         fs.String("graph", "", "graphula/v1 escalation graph for -auto (default: the graph compiled into tided)"),
	}
}

// flagToken reads one command-line argument the way the flag package does: "-name", "--name" or
// "-name=value". ok is false for an argument that is not a flag, such as an address.
func flagToken(arg string) (name string, hasValue, ok bool) {
	if len(arg) < 2 || arg[0] != '-' {
		return "", false, false
	}
	rest := arg[1:]
	if rest[0] == '-' {
		rest = rest[1:]
	}
	if rest == "" || rest[0] == '-' || rest[0] == '=' {
		return "", false, false
	}
	name, _, hasValue = strings.Cut(rest, "=")
	return name, hasValue, true
}

func boolFlag(f *flag.Flag) bool {
	b, ok := f.Value.(interface{ IsBoolFlag() bool })
	return ok && b.IsBoolFlag()
}

// splitFetchArgs separates the arguments into the ones that are not flags and the flags, so a
// flag may stand before or after the address. A flag that takes a value keeps the argument after it.
func splitFetchArgs(fs *flag.FlagSet, args []string) (positional, flags []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		name, hasValue, isFlag := flagToken(a)
		if !isFlag {
			positional = append(positional, a)
			continue
		}
		flags = append(flags, a)
		if f := fs.Lookup(name); f != nil && !hasValue && !boolFlag(f) && i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	return positional, flags
}

// fetchIsOneShot reports whether the arguments of `tided fetch` ask for the fetch of one address:
// they carry an argument that is not a flag, or a flag only that form has. Everything else is the
// scheduled fetch of the store, whose own flags are in scheduled. The spelling of the address
// plays no part, so an address the fetch will refuse is still refused as one address and never
// read as a request to fetch the store.
func fetchIsOneShot(args []string, scheduled *flag.FlagSet) bool {
	oneShot, _ := newOneShotFlags(io.Discard)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return i+1 < len(args)
		}
		name, hasValue, isFlag := flagToken(a)
		if !isFlag {
			return true
		}
		if f := scheduled.Lookup(name); f != nil {
			if !hasValue && !boolFlag(f) {
				i++
			}
			continue
		}
		if oneShot.Lookup(name) != nil {
			return true
		}
	}
	return false
}

// asksForJSON reports whether the arguments carry -json. It is read before the flags are parsed,
// so an argument the command rejects is answered as data too.
func asksForJSON(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		name, hasValue, isFlag := flagToken(a)
		if !isFlag || name != "json" {
			continue
		}
		if !hasValue {
			return true
		}
		_, v, _ := strings.Cut(a, "=")
		on, err := strconv.ParseBool(v)
		return err == nil && on
	}
	return false
}

// configFailure is the typed result of a command that could not run as asked: an argument it
// rejects before any request, or a step on this machine that failed after the fetch.
func configFailure(err error) fetchResult {
	class, reason, _, _ := fetch.ClassifyError(err)
	if class != fetch.OutcomeFailedConfig {
		class, reason = fetch.OutcomeFailedConfig, fetch.ReasonInvalidRequest
	}
	return fetchResult{
		WorkerResponse: fetch.WorkerResponse{Error: err.Error(), Outcome: class, Reason: reason},
		Next:           policy.NextFixConfig,
	}
}

// checkWritableDir makes dir and proves a file can be created in it, before any request is made.
func checkWritableDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tided-write-check-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	return os.Remove(name)
}

func runFetchOneShot(args []string, stdout, stderr io.Writer) error {
	fs, opt := newOneShotFlags(stderr)
	shape, driver, render, renderWait := opt.shape, opt.driver, opt.render, opt.renderWait
	capture, toolsFlag, parsersFlag, readerName := opt.capture, opt.tools, opt.parsers, opt.reader
	headerEnvFlag, maxBytes, screenshotOut, outPath := opt.headerEnv, opt.maxBytes, opt.screenshotOut, opt.out
	viewport, fullPage, waitSelector := opt.viewport, opt.fullPage, opt.waitSelector
	asJSON, auto, graphPath := opt.asJSON, opt.auto, opt.graph

	// With -json every way out of the command answers with one JSON object on stdout: the fetch
	// result, or failed_config for an argument the command rejects and for a local step that
	// failed. The exit status is non-zero for each failure.
	jsonAsked := asksForJSON(args)
	emitted := false
	emit := func(r fetchResult) error {
		emitted = true
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	}
	refuse := func(err error) error {
		if jsonAsked && !emitted && !errors.Is(err, flag.ErrHelp) {
			if eerr := emit(configFailure(err)); eerr != nil {
				return eerr
			}
		}
		return err
	}

	positional, flagArgs := splitFetchArgs(fs, args)
	if err := fs.Parse(flagArgs); err != nil {
		return refuse(err)
	}
	jsonAsked = *asJSON
	positional = append(positional, fs.Args()...)
	if len(positional) == 0 {
		return refuse(errors.New("fetch takes the address to fetch: tided fetch <url>"))
	}
	if len(positional) > 1 {
		return refuse(fmt.Errorf("fetch takes one address, got %d: %s", len(positional), strings.Join(positional, " ")))
	}
	targetURL := positional[0]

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
			return refuse(err)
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
			return refuse(herr)
		}
		resolvedHeaders, herr = fetch.ResolveHeadersEnv(hm)
		if herr != nil {
			return refuse(herr)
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
		WaitSelector: strings.TrimSpace(*waitSelector),
	}

	// What the command would reject is rejected before any request is made.
	graph := strings.TrimSpace(*graphPath)
	if *auto {
		if req.Driver != "" || req.Render || effCapture != "" || len(tools) > 0 || req.Reader != "" || strings.TrimSpace(*screenshotOut) != "" {
			return refuse(fmt.Errorf("-auto chooses the driver itself: use it without -driver, -render, -capture, -tools, -reader or -screenshot-out"))
		}
		if graph != "" {
			if err := policy.CheckFetchGraph(context.Background(), graph); err != nil {
				return refuse(fmt.Errorf("-graph: %w", err))
			}
		}
	} else if graph != "" {
		return refuse(fmt.Errorf("-graph applies to -auto"))
	}
	if req.WaitSelector != "" && !*auto && !fetch.IsExternalDriver(req.Driver) {
		// An element to wait for needs a driver that looks for it. The built-in browser holds a
		// page for a time and a plain fetch never loads it, so the flag is refused here and
		// never dropped without a word.
		return refuse(fmt.Errorf("-wait-selector needs an external browser driver (-driver %s) or -auto: the built-in browser and a plain fetch cannot wait for an element",
			strings.Join(externalBrowserDrivers, ", -driver ")))
	}
	if shotPath := strings.TrimSpace(*screenshotOut); shotPath != "" {
		if err := checkWritableDir(filepath.Dir(shotPath)); err != nil {
			return refuse(fmt.Errorf("-screenshot-out: %w", err))
		}
	}
	if dst := strings.TrimSpace(*outPath); dst != "" {
		dir := filepath.Dir(dst)
		if effCapture == fetch.CapturePackage {
			dir = dst
		}
		if err := checkWritableDir(dir); err != nil {
			return refuse(fmt.Errorf("-out: %w", err))
		}
	}

	var result fetchResult
	var runErr error
	if *auto {
		result, runErr = runFetchAuto(context.Background(), req, graph)
		if !*asJSON {
			printHops(stderr, result.Hops)
		}
	} else {
		workerResp, werr := runFetchWorker(context.Background(), req)
		result, runErr = resultForSingleFetch(req, workerResp, werr), werr
	}
	if runErr != nil {
		// A failed fetch still answers as data: the typed object on stdout with -json, one typed
		// line on stderr otherwise. The exit status stays non-zero.
		if *asJSON {
			if eerr := emit(result); eerr != nil {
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
	if !*asJSON && resp.Title != "" {
		fmt.Fprintln(stderr, "fetch: title="+resp.Title)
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
			return refuse(fmt.Errorf("no PNG screenshot returned by driver %q", req.Driver))
		}
		if err := os.MkdirAll(filepath.Dir(shotPath), 0o755); err != nil {
			return refuse(fmt.Errorf("create screenshot directory: %w", err))
		}
		if err := os.WriteFile(shotPath, pngBytes, 0o644); err != nil {
			return refuse(fmt.Errorf("write screenshot: %w", err))
		}
		sum := sha256.Sum256(pngBytes)
		fmt.Fprintf(stderr, "saved screenshot.png (%d bytes, sha256=%s) -> %s\n", len(pngBytes), hex.EncodeToString(sum[:8]), shotPath)
	}

	// Write full bundle or primary output if -out is supplied.
	if dst := strings.TrimSpace(*outPath); dst != "" {
		if effCapture == fetch.CapturePackage {
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return refuse(fmt.Errorf("create output directory: %w", err))
			}
			for _, f := range resp.Files {
				clean := filepath.Clean(f.Path)
				if clean == "." || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
					continue
				}
				p := filepath.Join(dst, clean)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					return refuse(err)
				}
				if err := os.WriteFile(p, f.Content, 0o644); err != nil {
					return refuse(err)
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
					return refuse(err)
				}
				if err := os.WriteFile(dst, targetFile.Content, 0o644); err != nil {
					return refuse(err)
				}
				fmt.Fprintf(stderr, "wrote %s (%d bytes) -> %s\n", targetFile.Path, len(targetFile.Content), dst)
			}
		}
	}

	if *asJSON {
		return emit(result)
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
