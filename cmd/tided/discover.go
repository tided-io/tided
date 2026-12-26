package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/budget"
	"github.com/tided-io/tided/internal/discover"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/policy"
	"github.com/tided-io/tided/internal/search"
	"github.com/tided-io/tided/internal/store"
)

// runDiscoverWorker runs one discovery request inside an isolated `discover-worker` subprocess.
// Tests in package main may substitute an in-memory runner.
var runDiscoverWorker = func(ctx context.Context, req discover.Request) (discover.Report, error) {
	return discover.RunWorker(ctx, "", req)
}

// runSearch executes one BYOK ephemeral seed search before discovery starts.
// Tests in package main may substitute an in-memory runner.
var runSearch = search.Execute

func discoverWorkerCommand() error {
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 2<<20))
	if err != nil {
		return fmt.Errorf("read discover request: %w", err)
	}
	var req discover.Request
	if err := json.Unmarshal(raw, &req); err != nil {
		return fmt.Errorf("decode discover request: %w", err)
	}
	rep, err := discover.ExecuteInWorker(context.Background(), req)
	if err != nil {
		rep = discover.Report{
			Schema: discover.SchemaVersion,
			Mode:   req.Mode,
			Driver: req.Driver,
			Error:  err.Error(),
		}
	}
	out, err := rep.MarshalCanonical()
	if err != nil {
		return fmt.Errorf("encode discover response: %w", err)
	}
	_, err = os.Stdout.Write(out)
	return err
}

func runDiscoverCLI(args []string) error {
	return runDiscoverCLITo(args, os.Stdout)
}

func runDiscoverCLITo(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("discover", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	mode := fs.String("mode", discover.ModeSurface, "discovery mode: probe, surface, relocate, or dig")
	project := fs.String("project", projectDefault(), "project name (when using -module)")
	moduleName := fs.String("module", "", "inspect or relocate a stored module by name")
	query := fs.String("query", "", "topic/keyword query to find seed URLs via -search before discovery")
	searchProvider := fs.String("search", "", "BYOK search provider for -query: brave, google, searxng, or external slug")
	searchLimit := fs.Int("search-limit", search.DefaultLimit, "maximum seed URLs selected from -query search results (1..20)")
	searchOnly := fs.Bool("search-only", false, "emit tided.search/v1 seed URLs without probing target sites")
	jsonOut := fs.Bool("json", true, "emit canonical tided.discovery/v1 JSON")
	emitTOML := fs.Bool("emit-toml", false, "emit reviewable tided.toml proposal (never writes disk)")
	featuresOut := fs.Bool("features", false, "emit graphula/v1-compatible JSONL feature row")
	graphPath := fs.String("graph", "", "optional graphula/v1 graph path to project -features output")
	maxDepth := fs.Int("max-depth", discover.DefaultMaxDepth, "maximum hop depth for -mode dig (0..5)")
	maxPages := fs.Int("max-pages", discover.DefaultMaxPages, "maximum page fetches across the run (1..100)")
	maxSitemaps := fs.Int("max-sitemaps", discover.DefaultMaxSitemaps, "maximum sitemap XML files expanded (0..20)")
	maxBytesStr := fs.String("max-bytes", "4MB", "per-fetch body ceiling (e.g. 4MB, 512KB)")
	hostIntervalStr := fs.String("host-interval", "250ms", "minimum per-origin delay (Go duration)")
	sameOrigin := fs.Bool("same-origin", true, "restrict discovery to seed origin(s) plus -allow-host")
	allowHostStr := fs.String("allow-host", "", "comma-separated additional allowed hosts")
	matchExpr := fs.String("match", "", "optional RE2 regex prioritizing matching URLs/labels in -mode dig")
	artifactExtStr := fs.String("artifact-ext", "", "comma-separated artifact extensions (e.g. .pdf,.zip,.xml)")
	driverName := fs.String("driver", "http", "discovery driver: http, chrome, or external slug")
	renderWaitStr := fs.String("render-wait", "", "bounded JS settle wait (0s..60s) for chrome or external drivers")
	timeoutStr := fs.String("timeout", "60s", "total discovery timeout (5s..300s)")

	reordered := reorderDiscoverArgs(args)
	if err := fs.Parse(reordered); err != nil {
		return err
	}
	_ = *jsonOut

	maxBytes, err := budget.ParseSize(*maxBytesStr)
	if err != nil {
		return fmt.Errorf("max-bytes %q: %w", *maxBytesStr, err)
	}
	hostInterval, err := time.ParseDuration(strings.TrimSpace(*hostIntervalStr))
	if err != nil || hostInterval < 0 {
		return fmt.Errorf("host-interval %q: want non-negative Go duration", *hostIntervalStr)
	}
	renderWait, err := fetch.ValidateRenderWait(*renderWaitStr)
	if err != nil {
		return err
	}
	timeout, err := time.ParseDuration(strings.TrimSpace(*timeoutStr))
	if err != nil {
		return fmt.Errorf("timeout %q: %w", *timeoutStr, err)
	}

	seeds := append([]string{}, fs.Args()...)
	baselineLinks := 0
	projHint := ""
	if strings.TrimSpace(*moduleName) != "" {
		m, err := store.Get(*project, strings.TrimSpace(*moduleName))
		if err != nil {
			return fmt.Errorf("no module %q in project %q", *moduleName, *project)
		}
		seeds = append(seeds, m.Source)
		projHint = m.Project
		if m.Shape == "links" {
			if body, _, err := store.Latest(m.Project, m.Name); err == nil {
				for _, ln := range strings.Split(strings.TrimSpace(string(body)), "\n") {
					if strings.TrimSpace(ln) != "" {
						baselineLinks++
					}
				}
			}
		}
	}

	qStr := strings.TrimSpace(*query)
	provStr := strings.TrimSpace(*searchProvider)
	if *searchOnly && qStr == "" {
		return errors.New("-search-only requires -query and -search")
	}
	if provStr != "" && qStr == "" {
		return errors.New("-search requires -query")
	}
	if qStr != "" && provStr == "" {
		return errors.New("-query requires -search (want brave, google, searxng, or external slug)")
	}

	var searchSummary *discover.SearchSummary
	if qStr != "" {
		searchTimeout := search.DefaultTimeout
		if timeout > 0 && timeout < searchTimeout {
			searchTimeout = timeout
		}
		if searchTimeout < search.MinTimeout {
			searchTimeout = search.MinTimeout
		}
		if searchTimeout > search.MaxTimeout {
			searchTimeout = search.MaxTimeout
		}
		srep, err := runSearch(context.Background(), search.Request{
			Provider:  provStr,
			Query:     qStr,
			Limit:     *searchLimit,
			TimeoutMS: searchTimeout.Milliseconds(),
		})
		if err != nil {
			return err
		}
		if *searchOnly {
			out, err := srep.MarshalCanonical()
			if err != nil {
				return err
			}
			_, err = w.Write(out)
			return err
		}
		selected := make([]string, 0, len(srep.Results))
		for _, r := range srep.Results {
			selected = append(selected, r.URL)
			seeds = append(seeds, r.URL)
		}
		if len(seeds) == 0 {
			return fmt.Errorf("%s search returned no valid seed URLs for query %q", srep.Provider, srep.Query)
		}
		searchSummary = &discover.SearchSummary{
			Provider:        srep.Provider,
			Query:           srep.Query,
			CandidatesFound: len(srep.Results) + srep.FilteredOut,
			FilteredOut:     srep.FilteredOut,
			SeedsSelected:   selected,
		}
	}

	if len(seeds) == 0 {
		return errors.New("usage: tided discover [-mode probe|surface|relocate|dig] [-query Q -search brave|google|searxng|SLUG] [flags] <url>...")
	}

	so := *sameOrigin
	req := discover.Request{
		Mode:           *mode,
		SeedURLs:       seeds,
		MaxDepth:       *maxDepth,
		MaxPages:       *maxPages,
		MaxSitemaps:    *maxSitemaps,
		MaxBytes:       maxBytes,
		HostIntervalMS: hostInterval.Milliseconds(),
		SameOrigin:     &so,
		AllowHosts:     splitCSVFlag(*allowHostStr),
		Match:          *matchExpr,
		ArtifactExts:   splitCSVFlag(*artifactExtStr),
		Driver:         strings.TrimSpace(*driverName),
		RenderWaitMS:   int(renderWait.Milliseconds()),
		TimeoutMS:      timeout.Milliseconds(),
		BaselineLinks:  baselineLinks,
	}
	if hostInterval > 0 && req.HostIntervalMS == 0 {
		req.HostIntervalMS = 1
	}

	normReq, err := req.NormalizeAndValidate()
	if err != nil {
		return err
	}

	if normReq.Mode == discover.ModeProbe && len(normReq.SeedURLs) > 1 {
		var graphSpec *policy.GraphSpec
		if *featuresOut && strings.TrimSpace(*graphPath) != "" {
			spec, err := policy.LoadGraphSpec(strings.TrimSpace(*graphPath))
			if err != nil {
				return err
			}
			graphSpec = &spec
		}
		batchCtx, cancel := context.WithTimeout(context.Background(), time.Duration(normReq.TimeoutMS)*time.Millisecond)
		defer cancel()

		reports := make([]discover.Report, 0, len(normReq.SeedURLs))
		var firstErr error
		succeeded := 0
		for _, seed := range normReq.SeedURLs {
			singleReq := normReq
			singleReq.SeedURLs = []string{seed}
			if dl, ok := batchCtx.Deadline(); ok {
				rem := time.Until(dl)
				if rem <= 0 {
					if firstErr == nil {
						firstErr = context.DeadlineExceeded
					}
					break
				}
				remMS := rem.Milliseconds()
				if remMS < 5000 {
					remMS = 5000
				}
				if remMS < singleReq.TimeoutMS {
					singleReq.TimeoutMS = remMS
				}
			}
			rep, werr := runDiscoverWorker(batchCtx, singleReq)
			if werr != nil {
				if firstErr == nil {
					firstErr = werr
				}
				// Worker crash (no structured report): fail immediately.
				if rep.Schema == "" {
					return werr
				}
			} else {
				succeeded++
			}
			rep.Search = searchSummary
			if *featuresOut {
				row := rep.PolicyFeatureRow("")
				if graphSpec != nil {
					row = policy.ProjectRow(row, *graphSpec)
				}
				line, err := row.MarshalCompact()
				if err != nil {
					return err
				}
				if _, err := w.Write(line); err != nil {
					return err
				}
				continue
			}
			reports = append(reports, rep)
		}
		if succeeded == 0 && firstErr != nil && !*featuresOut {
			return firstErr
		}
		if *featuresOut {
			return nil
		}
		if *emitTOML {
			merged := discover.Report{
				Schema:   discover.SchemaVersion,
				Mode:     discover.ModeProbe,
				Driver:   normReq.Driver,
				SeedURLs: normReq.SeedURLs,
				Search:   searchSummary,
			}
			for _, r := range reports {
				merged.Candidates = append(merged.Candidates, r.Candidates...)
				merged.RelocationCandidates = append(merged.RelocationCandidates, r.RelocationCandidates...)
			}
			_, err = io.WriteString(w, merged.EmitTOML(projHint))
			return err
		}
		var buf strings.Builder
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(reports); err != nil {
			return err
		}
		_, err = io.WriteString(w, buf.String())
		return err
	}

	rep, err := runDiscoverWorker(context.Background(), req)
	if err != nil {
		return err
	}
	rep.Search = searchSummary

	if *emitTOML {
		_, err = io.WriteString(w, rep.EmitTOML(projHint))
		return err
	}
	if *featuresOut {
		row := rep.PolicyFeatureRow("")
		if strings.TrimSpace(*graphPath) != "" {
			spec, err := policy.LoadGraphSpec(strings.TrimSpace(*graphPath))
			if err != nil {
				return err
			}
			row = policy.ProjectRow(row, spec)
		}
		line, err := row.MarshalCompact()
		if err != nil {
			return err
		}
		_, err = w.Write(line)
		return err
	}

	out, err := rep.MarshalCanonical()
	if err != nil {
		return err
	}
	_, err = w.Write(out)
	return err
}

func splitCSVFlag(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// reorderDiscoverArgs moves flags before positional URLs so callers may write either
// `tided discover -mode dig <url>` or `tided discover <url> -mode dig`.
func reorderDiscoverArgs(args []string) []string {
	boolFlags := map[string]bool{
		"-json": true, "--json": true,
		"-emit-toml": true, "--emit-toml": true,
		"-features": true, "--features": true,
		"-same-origin": true, "--same-origin": true,
		"-search-only": true, "--search-only": true,
	}
	var flagsPart, posPart []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			posPart = append(posPart, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flagsPart = append(flagsPart, a)
			if !strings.Contains(a, "=") && !boolFlags[a] && i+1 < len(args) {
				i++
				flagsPart = append(flagsPart, args[i])
			}
			continue
		}
		posPart = append(posPart, a)
	}
	return append(flagsPart, posPart...)
}
