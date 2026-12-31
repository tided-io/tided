// Command tided is the TIDED keeper CLI and daemon: declare sources, fetch on schedule,
// store content-addressed versions, and serve bounded reads with freshness attached over CLI and MCP.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	_ "time/tzdata"

	"github.com/tided-io/tided/internal/envelope"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/manifest"
	"github.com/tided-io/tided/internal/mcpserver"
	"github.com/tided-io/tided/internal/store"
	"github.com/tided-io/tided/internal/upkeep"
)

const usage = `tided — TIDED keeper CLI and MCP server

  tided add <url> [-project P] [-name N] [-schedule 1h] [-shape S] [-parsers LIST] [-driver D] [-render] [-render-wait D] [-capture snapshot|package|screenshot] [-tools LIST] [-host-interval D] [-max-pages N]  declare a module and fetch it once
  tided fetch [-project P] [-force] [-concurrency N] [-shard i/N] [-quiet]   fetch every module whose schedule is due
  tided fetch <url> [-driver D] [-shape S] [-render-wait D] [-capture M] [-tools LIST] [-screenshot-out FILE.png] [-full-page] [-viewport W,H] [-wait-selector CSS] [-out PATH] [-json]  one-shot isolated fetch or PNG snapshot without declaring a module
  tided fetch <url> -auto [-graph FILE] [-json]                           one-shot fetch that takes the one next step the escalation policy names (browser driver, probe)
  tided daemon [-project P] [-tick 10s] [-stop-without-store]                keep fetching on schedule until stopped
  tided status [-project P] [-json]                                          modules, last fetch, fresh or stale, versions
  tided read <module> [-project P] [-path P] [-version N | -as-of RFC3339] [-start 0] [-max-bytes N] [-harness H]  the envelope for a bounded slice, under the project's budget
  tided versions <module> [-project P] [-limit N] [-json]                    list retained snapshot versions (R-58)
  tided diff <module> [fromV] [toV] [-project P] [-path P] [-max-bytes N] [-json]  bounded unified diff between retained versions (R-58)
  tided removals <module> [-project P] [-limit N] [-json]                    list paths/items dropped across versions (R-58)
  tided grep <module> <pattern> [-project P]                                 matching lines with the freshness line first
  tided sync [-once]                                                         apply the tided.toml found from here and fetch its modules once
  tided mcp [-project P] [-default-project P]                                serve the project over MCP on stdio (read-only)
  tided mcp -fetch [-fetch-allow HOSTS] [-fetch-per-day N] [-fetch-ttl D] [-fetch-keep N] [-fetch-driver NAME | -fetch-graph FILE]  also offer tided_fetch: one page per call, bounded and typed
  tided agent install|uninstall claude|codex|antigravity|all [-scope user|project] [-fetch] [-hook] [-dry-run]  register the server, skills and hook with an agent harness
  tided agent status | rules [-file PATH] | hook                              show what is registered, print the instruction-file block, answer a Claude Code hook
  tided parse [-url URL] [-representation R] [-content-type CT] [-only LIST] [-jsonl] [FILE...]  extract tided.page-components/v1 offline
  tided discover [-mode probe|surface|relocate|dig] [-query Q -search brave|google|searxng|SLUG] [-emit-toml] [-features] [flags] [url...]  bounded source discovery, BYOK seed search, relocation recovery, and digging
  tided features [-project P] [-module M] [-graph PATH]                       export deterministic policy feature JSONL rows (null for unobserved)
  tided gate -graph PATH [-input PATH|-] [-compare PATH] [-output ID]... [-project P] [-module M] [-bin PATH]  evaluate stored or piped feature rows via an external graphula binary
  tided upkeep register|check|status|pause|resume -manifest PATH              maintain explicitly bound references
  tided upkeep list                                                         list scheduled upkeep tasks
  tided corridor check [-project P] [-module M] [-detector auto|headers|sitemap|feed|hub] [-hub-url URL] [-json]  local change-detection watchers (DR-007)
  tided invalidate <module> [-project P] [-by REASON]                        record a causal invalidation event (DR-007)
  tided recipe <show|set|reset> ...                                          inspect, pin, or reset learned fetch recipes (driver, JS wait, selector)
  tided install [-tick 10s] [-concurrency 16] [-shard i/N] [-dry-run]        register a per-user background daemon (launchd / systemd)
  tided uninstall [--purge] [-dry-run]                                       remove the per-user daemon registration

The project is the one named by the tided.toml found from the working directory upward, else the
directory's name. Store: $TIDED_HOME or the platform path.
`

// projectDefault is the manifest's project when a tided.toml is found from the working directory
// upward, else the directory's name.
func projectDefault() string {
	wd, _ := os.Getwd()
	if m, err := manifest.LoadFrom(wd); err == nil {
		return m.Project.Name
	}
	return filepath.Base(wd)
}

// mcpProject resolves the project `tided mcp` serves: -project when given, else the project of
// the tided.toml found from dir upward, else -default-project when given, else dir's name. A
// registration made once for a user therefore serves the repository the harness was opened in,
// and a project of the operator's choice everywhere else (DR-012 item 7).
func mcpProject(dir string, explicit bool, project, fallback string) (string, error) {
	if explicit {
		return project, nil
	}
	if m, err := manifest.LoadFrom(dir); err == nil {
		return m.Project.Name, nil
	}
	if fallback = strings.TrimSpace(fallback); fallback != "" {
		if err := store.ValidateIdent(fallback); err != nil {
			return "", fmt.Errorf("-default-project: %w", err)
		}
		return fallback, nil
	}
	return filepath.Base(dir), nil
}

// applyManifest writes the manifest's modules into the store when one is found; silent when none.
func applyManifest() {
	wd, _ := os.Getwd()
	m, err := manifest.LoadFrom(wd)
	if err != nil {
		if !errors.Is(err, manifest.ErrNone) {
			fmt.Fprintln(os.Stderr, "manifest:", err)
		}
		return
	}
	if _, err := m.Apply(); err != nil {
		fmt.Fprintln(os.Stderr, "manifest:", err)
	}
}

func nameFromURL(u string) string {
	s := strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://")
	s = strings.TrimSuffix(s, "/")
	s = strings.NewReplacer("/", "-", "?", "-", "&", "-", "=", "-", ".", "-", ":", "-").Replace(s)
	if len(s) > 60 {
		s = s[:60]
	}
	return strings.Trim(s, "-")
}

// pidFile holds the daemon's pid; "" is the daemon that serves every project.
func pidFile(project string) string {
	if project == "" {
		return filepath.Join(store.Root(), "daemon.pid")
	}
	return filepath.Join(store.Root(), "daemon-"+project+".pid")
}

func daemonPID(project string) (int, bool) {
	b, err := os.ReadFile(pidFile(project))
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, false
	}
	if !alive(pid) {
		return 0, false
	}
	return pid, true
}

func daemonRunning(project string) bool {
	_, ok := daemonPID(project)
	return ok
}

// ensureDaemon starts `tided daemon` detached from this process when none is running,
// returning whether a new daemon was started and its PID.
func ensureDaemon(project string) (started bool, pid int, err error) {
	if err := os.MkdirAll(store.Root(), 0o755); err != nil {
		return false, 0, err
	}
	unlock, lerr := store.LockPath(filepath.Join(store.Root(), daemonLockName))
	if lerr != nil {
		return false, 0, lerr
	}
	defer unlock()

	if existing, ok := daemonPID(project); ok {
		return false, existing, nil
	}
	self, err := os.Executable()
	if err != nil {
		return false, 0, err
	}
	logf, err := os.OpenFile(filepath.Join(store.Root(), "daemon.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return false, 0, err
	}
	// Nobody supervises this daemon once the command returns, so it is told to stop when the
	// store it was started for goes away. The lock file taken above is part of what it watches.
	c := exec.Command(self, "daemon", "-stop-without-store")
	c.Stdout, c.Stderr = logf, logf
	detach(c)
	if err := c.Start(); err != nil {
		_ = logf.Close()
		return false, 0, err
	}
	_ = logf.Close()
	if err := os.WriteFile(pidFile(project), []byte(strconv.Itoa(c.Process.Pid)), 0o644); err != nil {
		return true, c.Process.Pid, err
	}
	return true, c.Process.Pid, nil
}

func fetchOne(m store.Module) (changed bool, err error) {
	if m.Shape == "news" {
		return fetchNews(m)
	}
	if m.Shape == "folder" {
		files, err := fetch.Folder(m.Source)
		if err != nil {
			store.RecordAttempt(m.Project, m.Name, err)
			return false, err
		}
		return store.PutFiles(m.Project, m.Name, files)
	}
	st := store.GetState(m.Project, m.Name)
	maxBytes := envelope.Ceilings(m.Project).BytesPerFetch
	resp, recipe, err := runFetchWithRecipeEscalation(
		context.Background(),
		m,
		st,
		maxBytes,
		runFetchWorker,
		runFetchWorker,
	)
	if err != nil {
		store.RecordAttempt(m.Project, m.Name, err)
		maybeRecordRelocationHint(m, err)
		return false, err
	}
	if resp.NotModified {
		if err := store.TouchNotModifiedWithPolicy(m.Project, m.Name, resp.ETag, resp.LastModified, resp.RobotsPolicy); err != nil {
			store.RecordAttempt(m.Project, m.Name, err)
			return false, err
		}
		return false, nil
	}
	var srcAsOf time.Time
	if resp.SourceAsOf != "" {
		if parsed, perr := time.Parse(time.RFC3339, resp.SourceAsOf); perr == nil {
			srcAsOf = parsed.UTC()
		}
	}
	return store.PutFilesWithMeta(m.Project, m.Name, resp.ToStoreFiles(), store.PutMeta{
		ETag:            resp.ETag,
		LastModified:    resp.LastModified,
		SourceAsOf:      srcAsOf,
		SourceAsOfBasis: resp.SourceAsOfBasis,
		Recipe:          recipe,
		RobotsPolicy:    resp.RobotsPolicy,
	})
}

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	if cmd == "fetch-worker" {
		if err := fetchWorkerCommand(args); err != nil {
			fmt.Fprintln(os.Stderr, "fetch-worker:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "agent" {
		os.Exit(runAgent(args, os.Stdin, os.Stdout, os.Stderr))
	}
	if cmd == "discover-worker" {
		if err := discoverWorkerCommand(); err != nil {
			fmt.Fprintln(os.Stderr, "discover-worker:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "news-worker" {
		if err := newsWorkerCommand(); err != nil {
			fmt.Fprintln(os.Stderr, "news-worker:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "upkeep-worker" {
		if err := upkeepWorkerCommand(); err != nil {
			fmt.Fprintln(os.Stderr, "upkeep-worker:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "discover" {
		if err := runDiscoverCLI(args); err != nil {
			fmt.Fprintln(os.Stderr, "discover:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "upkeep" {
		if err := upkeepCommand(args); err != nil {
			fmt.Fprintln(os.Stderr, "upkeep:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "parse" {
		if err := parseCommand(args); err != nil {
			fmt.Fprintln(os.Stderr, "parse:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "features" {
		if err := runFeaturesCLI(args); err != nil {
			fmt.Fprintln(os.Stderr, "features:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "gate" {
		if err := runGateCLI(args); err != nil {
			fmt.Fprintln(os.Stderr, "gate:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "corridor" {
		if err := corridorCommand(args); err != nil {
			fmt.Fprintln(os.Stderr, "corridor:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "invalidate" {
		if err := invalidateCommand(args, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "invalidate:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "recipe" {
		if err := recipeCommand(args, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "recipe:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "versions" {
		if err := versionsCommand(args, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "versions:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "diff" {
		if err := diffCommand(args, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "diff:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "removals" {
		if err := removalsCommand(args, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "removals:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "install" {
		if err := installCommand(args, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "install:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "uninstall" {
		if err := uninstallCommand(args, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "uninstall:", err)
			os.Exit(1)
		}
		return
	}
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	project := fs.String("project", projectDefault(), "project name")
	switch cmd {
	case "add":
		name := fs.String("name", "", "module name (default: from the url)")
		schedule := fs.String("schedule", "1h", "refresh schedule, a Go duration")
		shape := fs.String("shape", "page", "page (html stripped to text), pages (link-walk under prefix), raw, json (indented), feed (rss/atom as text), links (resolved sorted html hyperlinks), components (structured HTML5 tided.page-components/v1 JSON), or news (articles with evidence); folder modules come from tided.toml")
		parsersFlag := fs.String("parsers", "", "comma-separated parser modules for shape=components or capture=package (all, text, links, controls, frames, scripts, script_syntax, tables, media)")
		driverFlag := fs.String("driver", "", "fetch driver: http, chrome, or operator-installed external slug (e.g. playwright)")
		renderWaitFlag := fs.String("render-wait", "", "bounded JS settle wait duration (0s..60s) for headless render or external drivers")
		captureFlag := fs.String("capture", "", "capture mode: snapshot (default), package (multi-file bundle), or screenshot (PNG + index)")
		toolsFlag := fs.String("tools", "", "comma-separated opt-in tools (redirect_trace, screenshot)")
		render := fs.Bool("render", false, "render JavaScript via a local Chrome/Chromium binary (errored: no browser if absent)")
		hostInterval := fs.String("host-interval", "", "minimum per-origin request interval, a Go duration")
		maxPages := fs.Int("max-pages", 0, "maximum pages to fetch for shape=pages")
		headerEnvFlag := fs.String("header-env", "", "comma-separated Header=ENV_VAR auth mappings resolved at fetch time (R-38)")
		// flags may follow the url
		var url string
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			url, args = args[0], args[1:]
		}
		_ = fs.Parse(args)
		if url == "" {
			fmt.Fprintln(os.Stderr, "add needs a url")
			os.Exit(2)
		}
		if err := store.DeclarableProject(*project); err != nil {
			fmt.Fprintln(os.Stderr, "add:", err)
			os.Exit(2)
		}
		if *name == "" {
			*name = nameFromURL(url)
		}
		var parsers []string
		if strings.TrimSpace(*parsersFlag) != "" {
			for _, p := range strings.Split(*parsersFlag, ",") {
				if p = strings.TrimSpace(p); p != "" {
					parsers = append(parsers, p)
				}
			}
		}
		var tools []string
		if strings.TrimSpace(*toolsFlag) != "" {
			for _, t := range strings.Split(*toolsFlag, ",") {
				if t = strings.TrimSpace(t); t != "" {
					tools = append(tools, t)
				}
			}
		}
		var headersEnv map[string]string
		if strings.TrimSpace(*headerEnvFlag) != "" {
			var herr error
			headersEnv, herr = parseHeaderEnvFlag(*headerEnvFlag)
			if herr != nil {
				fmt.Fprintln(os.Stderr, "add:", herr)
				os.Exit(2)
			}
		}
		m := store.Module{
			Project:      *project,
			Name:         *name,
			Source:       url,
			Schedule:     *schedule,
			Shape:        *shape,
			Render:       *render,
			HostInterval: *hostInterval,
			MaxPages:     *maxPages,
			Parsers:      parsers,
			Driver:       strings.TrimSpace(*driverFlag),
			RenderWait:   strings.TrimSpace(*renderWaitFlag),
			Capture:      strings.TrimSpace(*captureFlag),
			Tools:        tools,
			HeadersEnv:   headersEnv,
		}
		if err := store.Add(m); err != nil {
			fmt.Fprintln(os.Stderr, "add:", err)
			os.Exit(1)
		}
		if _, err := fetchOne(m); err != nil {
			fmt.Fprintln(os.Stderr, "first fetch:", err)
			os.Exit(1)
		}
		fmt.Printf("added %s/%s ← %s (every %s, shape %s)\n", m.Project, m.Name, m.Source, m.Schedule, m.Shape)
		if started, pid, err := ensureDaemon(""); err != nil {
			fmt.Fprintln(os.Stderr, "daemon:", err)
		} else if !daemonRunning("") {
			fmt.Fprintln(os.Stderr, "daemon: started but not found running")
		} else if started {
			fmt.Printf("daemon: started (pid %d, store %s)\n", pid, store.Root())
		} else {
			fmt.Printf("daemon: running (pid %d, store %s)\n", pid, store.Root())
		}
	case "fetch":
		force := fs.Bool("force", false, "fetch even when not due")
		conc := fs.Int("concurrency", envConcurrency(), "max concurrent fetches across distinct origins")
		shardSpec := fs.String("shard", envShard(), "optional origin-hash shard i/N (for example 1/4)")
		quiet := fs.Bool("quiet", false, "emit one summary line instead of per-module status lines")
		// An argument that is not a flag is an address: the fetch of that one address, however it
		// is spelled. The scheduled fetch of the store takes flags only.
		if fetchIsOneShot(args, fs) {
			if err := runFetchOneShot(args, os.Stdout, os.Stderr); err != nil {
				fmt.Fprintln(os.Stderr, "fetch:", err)
				os.Exit(1)
			}
			return
		}
		_ = fs.Parse(args)
		if fs.NArg() > 0 {
			fmt.Fprintf(os.Stderr, "fetch: unexpected argument %q\n", fs.Arg(0))
			os.Exit(2)
		}
		sh, serr := store.ParseShard(*shardSpec)
		if serr != nil {
			fmt.Fprintln(os.Stderr, "fetch:", serr)
			os.Exit(2)
		}
		scope := ""
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "project" {
				scope = *project
			}
		})
		if err := fetchDueWithOptions(FetchOptions{
			Project:     scope,
			Force:       *force,
			Concurrency: *conc,
			Shard:       sh,
			Quiet:       *quiet,
		}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "daemon":
		defTick := 10 * time.Second
		if v, err := time.ParseDuration(os.Getenv("TIDED_TICK")); err == nil && v > 0 {
			defTick = v
		}
		tick := fs.Duration("tick", defTick, "how often to check schedules ($TIDED_TICK sets the default)")
		conc := fs.Int("concurrency", envConcurrency(), "max concurrent fetches across distinct origins")
		shardSpec := fs.String("shard", envShard(), "optional origin-hash shard i/N (for example 1/4)")
		quiet := fs.Bool("quiet", false, "emit one summary line per pass instead of per-module lines")
		stopWithoutStore := fs.Bool("stop-without-store", false, "stop when the store is removed, emptied or replaced; for the daemon a command starts for you (tided add, tided sync, tided upkeep register), which leaves the daemon.lock this needs")
		_ = fs.Parse(args)
		sh, serr := store.ParseShard(*shardSpec)
		if serr != nil {
			fmt.Fprintln(os.Stderr, "daemon:", serr)
			os.Exit(2)
		}
		scope := ""
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "project" {
				scope = *project
			}
		})
		fmt.Fprintf(os.Stderr, "tided daemon: projects %q, tick %s, concurrency %d, shard %q, store %s\n", scope, *tick, normalizeConcurrency(*conc), *shardSpec, store.Root())
		var watch *storeWatch
		if *stopWithoutStore {
			// The command that started this daemon made the store and left its lock file there.
			// A store that is already gone is not made again: there is nothing to serve.
			w, werr := watchStore(store.Root())
			switch {
			case werr == nil:
				watch = w
				defer watch.close()
			case storeMissing(werr):
				fmt.Fprintf(os.Stderr, "tided daemon: store %s is gone (%v); not starting\n", store.Root(), werr)
				return
			default:
				fmt.Fprintf(os.Stderr, "tided daemon: store %s cannot be watched (%v); running without the check\n", store.Root(), werr)
			}
		} else {
			_ = os.MkdirAll(store.Root(), 0o755)
		}
		storeGone := func() bool {
			if watch == nil {
				return false
			}
			what := watch.lost()
			if what == "" {
				return false
			}
			fmt.Fprintf(os.Stderr, "tided daemon: store %s %s; stopping\n", watch.root, what)
			return true
		}
		if storeGone() {
			return
		}
		// The command that started this daemon has written the pid file already, and a file that
		// names this process is left as it is: writing it again puts a file back into a store
		// that is being removed. A removal that has taken the pid file and not yet the lock file
		// still gets one back here, and the check before the next pass stops the daemon then.
		if pid, ok := daemonPID(scope); !ok || pid != os.Getpid() {
			_ = os.WriteFile(pidFile(scope), []byte(strconv.Itoa(os.Getpid())), 0o644)
		}
		var pool *fetch.WorkerPool
		if strings.TrimSpace(os.Getenv("TIDED_WORKER_BIN")) == "" {
			slots, perSlot := poolShapeFor(*conc)
			pool = fetch.NewWorkerPool("", slots, perSlot)
			defer pool.Close()
		}
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		ticker := time.NewTicker(*tick)
		defer ticker.Stop()
		leadTime := (*tick * 9) / 10
		upkeep.UseIsolatedWorker("")
		references := newUpkeepRunner(func() error { return upkeep.Tick(store.Root()) }, os.Stderr)
		defer references.stop(upkeepStopWait)
		runTick := func() {
			if scope == "" {
				references.start()
			}
			_ = fetchDueWithOptions(FetchOptions{
				Project:     scope,
				Concurrency: *conc,
				Shard:       sh,
				Pool:        pool,
				DueLeadTime: leadTime,
				Quiet:       *quiet,
			})
		}
		if storeGone() {
			return
		}
		runTick()
		for {
			select {
			case <-sigCh:
				return
			case <-ticker.C:
				if storeGone() {
					return
				}
				runTick()
			}
		}
	case "status":
		asJSON := fs.Bool("json", false, "output machine-readable JSON")
		_ = fs.Parse(args)
		scope := ""
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "project" {
				scope = *project
			}
		})
		if *asJSON {
			out, err := formatStatusJSON(scope)
			if err != nil {
				fmt.Fprintln(os.Stderr, "status:", err)
				os.Exit(1)
			}
			os.Stdout.Write(out)
			return
		}
		mods, _ := store.List(scope)
		w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "PROJECT\tMODULE\tSHAPE\tSCHEDULE\tLAST FETCH\tSTATE\tVERSIONS\tCHANGED SINCE")
		for _, m := range mods {
			st := store.GetState(m.Project, m.Name)
			state := "fresh"
			if store.Stale(m, st) {
				state = "STALE"
			}
			last, chg := "-", "-"
			if !st.LastSuccess.IsZero() {
				last = st.LastSuccess.UTC().Format("2006-01-02 15:04:05Z")
			}
			if !st.ChangedSince.IsZero() {
				chg = st.ChangedSince.UTC().Format("2006-01-02 15:04:05Z")
			}
			errs := ""
			if brief := formatRecipeBrief(st.Recipe); brief != "" {
				errs += "  [recipe:" + brief + "]"
			}
			if st.RobotsPolicy == fetch.RobotsPolicyOptOut {
				errs += "  [robots:opt-out]"
			}
			if n := len(st.Errors); n > 0 {
				errs += fmt.Sprintf("  (%d errors: %s)", n, st.Errors[n-1])
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s%s\n", m.Project, m.Name, m.Shape, m.Schedule, last, state, st.Versions, chg, errs)
		}
		w.Flush()
	case "read":
		start := fs.Int("start", 0, "byte offset")
		maxBytes := fs.Int("max-bytes", 0, "most bytes to return (the project's bytes_per_read at most)")
		harness := fs.String("harness", "cli", "harness name the read is charged to")
		path := fs.String("path", "", "one stored path (news defaults to its index; folders default to joined content)")
		versionFlag := fs.Int("version", 0, "optional retained version number (0 = latest)")
		asOfFlag := fs.String("as-of", "", "optional RFC3339 UTC timestamp to read newest retained version at or before as-of")
		framing := fs.String("framing", envelope.FramingNone, "DR-008 framing mode: none (default JSON) or delimited (two-block nonce fence)")
		var name string
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			name, args = args[0], args[1:]
		}
		_ = fs.Parse(args)
		m, err := store.Get(*project, name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "no module %q in project %q\n", name, *project)
			os.Exit(1)
		}
		ver := *versionFlag
		if strings.TrimSpace(*asOfFlag) != "" {
			if ver > 0 {
				fmt.Fprintln(os.Stderr, "read: pass either -version or -as-of, not both")
				os.Exit(2)
			}
			parsed, perr := time.Parse(time.RFC3339, strings.TrimSpace(*asOfFlag))
			if perr != nil {
				fmt.Fprintf(os.Stderr, "read: invalid -as-of timestamp: %v\n", perr)
				os.Exit(2)
			}
			vmeta, rerr := store.ResolveVersionAt(m.Project, m.Name, parsed)
			if rerr != nil {
				fmt.Fprintln(os.Stderr, rerr)
				os.Exit(1)
			}
			ver = vmeta.Version
		}
		var content []byte
		var mime string
		uri := "tided://" + m.Project + "/" + m.Name + "/" + store.Path
		if *path != "" {
			uri = "tided://" + m.Project + "/" + m.Name + "/" + *path
		}
		var vmeta store.VersionSummary
		if ver > 0 {
			content, mime, vmeta, err = store.ReadVersion(m.Project, m.Name, ver, *path)
			if err == nil {
				uri = fmt.Sprintf("%s?version=%d", uri, vmeta.Version)
			}
		} else if *path != "" {
			content, mime, err = store.LatestPath(m.Project, m.Name, *path)
		} else {
			content, mime, err = store.Latest(m.Project, m.Name)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		env := envelope.ReadWithMeta(uri, m, content, mime, *start, *maxBytes, *harness)
		if ver > 0 {
			env = env.ForVersion(vmeta)
		}
		switch strings.ToLower(strings.TrimSpace(*framing)) {
		case "", envelope.FramingNone:
			fmt.Println(env.JSON())
		case envelope.FramingDelimited:
			metaJSON, fenced, _ := envelope.FrameDelimited(env)
			fmt.Println(metaJSON)
			if fenced != "" {
				fmt.Println(fenced)
			}
		default:
			fmt.Fprintf(os.Stderr, "read: unknown -framing %q (want none or delimited)\n", *framing)
			os.Exit(2)
		}
	case "grep":
		var name, pattern string
		if len(args) > 1 && !strings.HasPrefix(args[0], "-") {
			name, pattern, args = args[0], args[1], args[2:]
		}
		_ = fs.Parse(args)
		m, err := store.Get(*project, name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "no module %q in project %q\n", name, *project)
			os.Exit(1)
		}
		content, _, err := store.Latest(m.Project, m.Name)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Print(mcpserver.Grep(m, content, pattern))
	case "sync":
		once := fs.Bool("once", false, "fetch once without starting a daemon")
		force := fs.Bool("force", false, "fetch even when not due")
		conc := fs.Int("concurrency", envConcurrency(), "max concurrent fetches across distinct origins")
		shardSpec := fs.String("shard", envShard(), "optional origin-hash shard i/N (for example 1/4)")
		quiet := fs.Bool("quiet", false, "emit one summary line instead of per-module status lines")
		_ = fs.Parse(args)
		sh, serr := store.ParseShard(*shardSpec)
		if serr != nil {
			fmt.Fprintln(os.Stderr, "sync:", serr)
			os.Exit(2)
		}
		wd, _ := os.Getwd()
		m, err := manifest.LoadFrom(wd)
		if err != nil {
			fmt.Fprintln(os.Stderr, "sync:", err)
			os.Exit(1)
		}
		mods, err := m.Apply()
		if err != nil {
			fmt.Fprintln(os.Stderr, "sync:", err)
			os.Exit(1)
		}
		fmt.Printf("project %s: %d modules from %s\n", m.Project.Name, len(mods), m.Path)
		fetchErr := fetchDueWithOptions(FetchOptions{
			Project:       m.Project.Name,
			Force:         *force,
			Concurrency:   *conc,
			Shard:         sh,
			IgnoreBackoff: true,
			Quiet:         *quiet,
		})
		if fetchErr != nil {
			fmt.Fprintln(os.Stderr, fetchErr)
			os.Exit(1)
		}
		if *once {
			return
		}
		if started, pid, err := ensureDaemon(""); err != nil {
			fmt.Fprintln(os.Stderr, "daemon:", err)
		} else if started {
			fmt.Printf("daemon: started (pid %d, store %s)\n", pid, store.Root())
		} else {
			fmt.Printf("daemon: running (pid %d, store %s)\n", pid, store.Root())
		}
	case "gc":
		grace := fs.Duration("grace", 5*time.Minute, "minimum blob age before unreferenced shared blobs are removed")
		_ = fs.Parse(args)
		removed, err := store.GCBlobs(*grace)
		if err != nil {
			fmt.Fprintln(os.Stderr, "gc:", err)
			os.Exit(1)
		}
		fmt.Printf("gc: removed %d unreferenced blobs\n", removed)
	case "mcp":
		framing := fs.String("framing", envelope.FramingDelimited, "DR-008 framing mode: delimited (default) or none")
		defaultProject := fs.String("default-project", "", "project to serve when no tided.toml is found from the working directory upward")
		fetchOn := fs.Bool("fetch", false, "add the tided_fetch tool: one page per call, bounded and typed (DR-012); the default server has no network path")
		fetchAllow := fs.String("fetch-allow", "", "with -fetch: comma-separated hosts the tool may request (example.org, *.example.org, an IP literal); limits it to the HTTP fetch")
		fetchPerDay := fs.Int("fetch-per-day", defaultFetchPerDay, "with -fetch: fetches each harness may make per UTC day")
		fetchTTL := fs.Duration("fetch-ttl", defaultFetchTTL, "with -fetch: how long a fetched page answers repeat calls from the store")
		fetchKeep := fs.Int("fetch-keep", defaultFetchKeep, "with -fetch: fetched pages kept in the scratch project")
		fetchGraph := fs.String("fetch-graph", "", "with -fetch: graphula/v1 escalation graph (default: the graph compiled into tided)")
		fetchDriver := fs.String("fetch-driver", "", "with -fetch: read every page with this browser (chrome, browser, cdp, playwright, or another installed driver) and make no HTTP fetch first")
		_ = fs.Parse(args)
		explicitProject, allowSet := false, false
		var fetchFlags []string
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "project" {
				explicitProject = true
			}
			if f.Name == "fetch-allow" {
				allowSet = true
			}
			if strings.HasPrefix(f.Name, "fetch-") {
				fetchFlags = append(fetchFlags, "-"+f.Name)
			}
		})
		if !*fetchOn && len(fetchFlags) > 0 {
			fmt.Fprintf(os.Stderr, "mcp: %s applies with -fetch\n", strings.Join(fetchFlags, ", "))
			os.Exit(2)
		}
		applyManifest()
		wd, _ := os.Getwd()
		serve, perr := mcpProject(wd, explicitProject, *project, *defaultProject)
		if perr != nil {
			fmt.Fprintln(os.Stderr, "mcp:", perr)
			os.Exit(2)
		}
		opts := mcpserver.Options{Framing: *framing}
		if *fetchOn {
			fetcher, ferr := newMCPFetcher(mcpFetchConfig{Allow: *fetchAllow, AllowSet: allowSet, PerDay: *fetchPerDay, TTL: *fetchTTL, Keep: *fetchKeep, Graph: strings.TrimSpace(*fetchGraph), Driver: strings.TrimSpace(*fetchDriver)})
			if ferr != nil {
				fmt.Fprintln(os.Stderr, "mcp:", ferr)
				os.Exit(2)
			}
			opts.Fetch, opts.FetchNote = fetcher.fetch, fetcher.note()
		}
		if err := mcpserver.RunWithOptions(context.Background(), serve, opts); err != nil {
			fmt.Fprintln(os.Stderr, "mcp:", err)
			os.Exit(1)
		}
	default:
		fmt.Print(usage)
		os.Exit(2)
	}
}
