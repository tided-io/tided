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
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/tided-io/tided/internal/envelope"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/manifest"
	"github.com/tided-io/tided/internal/mcpserver"
	"github.com/tided-io/tided/internal/store"
	"github.com/tided-io/tided/internal/upkeep"
)

const usage = `tided — TIDED keeper CLI and MCP server

  tided add <url> [-project P] [-name N] [-schedule 1h] [-shape S] [-parsers LIST] [-driver D] [-render] [-render-wait D] [-capture snapshot|package|screenshot] [-tools LIST] [-host-interval D] [-max-pages N]  declare a module and fetch it once
  tided fetch [-project P] [-force]                                          fetch every module whose schedule is due
  tided daemon [-project P] [-tick 10s]                                      keep fetching on schedule until stopped
  tided status [-project P] [-json]                                          modules, last fetch, fresh or stale, versions
  tided read <module> [-project P] [-start 0] [-max-bytes N] [-harness H]    the envelope for a bounded slice, under the project's budget
  tided grep <module> <pattern> [-project P]                                 matching lines with the freshness line first
  tided sync [-once]                                                         apply the tided.toml found from here and fetch its modules once
  tided mcp [-project P]                                                     serve the project over MCP on stdio
  tided parse [-url URL] [-representation R] [-content-type CT] [-only LIST] [-jsonl] [FILE...]  extract tided.page-components/v1 offline
  tided discover [-mode probe|surface|relocate|dig] [-query Q -search brave|google|searxng|SLUG] [-emit-toml] [-features] [flags] [url...]  bounded source discovery, BYOK seed search, relocation recovery, and digging
  tided features [-project P] [-module M] [-graph PATH]                       export deterministic policy feature JSONL rows (null for unobserved)
  tided gate -graph PATH [-input PATH|-] [-compare PATH] [-output ID]... [-project P] [-module M] [-bin PATH]  evaluate stored or piped feature rows via an external graphula binary
  tided upkeep register|check|status|pause|resume -manifest PATH              maintain explicitly bound references
  tided upkeep list                                                         list scheduled upkeep tasks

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
	if existing, ok := daemonPID(project); ok {
		return false, existing, nil
	}
	self, err := os.Executable()
	if err != nil {
		return false, 0, err
	}
	if err := os.MkdirAll(store.Root(), 0o755); err != nil {
		return false, 0, err
	}
	logf, err := os.OpenFile(filepath.Join(store.Root(), "daemon.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return false, 0, err
	}
	c := exec.Command(self, "daemon")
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
	resp, err := runFetchWorker(context.Background(), workerReqForModuleWithState(m, maxBytes, st))
	if err != nil {
		store.RecordAttempt(m.Project, m.Name, err)
		return false, err
	}
	if resp.NotModified {
		if err := store.TouchNotModified(m.Project, m.Name, resp.ETag, resp.LastModified); err != nil {
			store.RecordAttempt(m.Project, m.Name, err)
			return false, err
		}
		return false, nil
	}
	return store.PutFilesWithValidators(m.Project, m.Name, resp.ToStoreFiles(), resp.ETag, resp.LastModified)
}

// fetchDue fetches every due module of the project (every project when project is ""). A source
// shared by several modules is fetched once per pass inside an isolated worker process and stored
// into each module.
func fetchDue(project string, force bool) error {
	var failures []error
	mods, _ := store.List(project)
	keyLimits := map[string]int{}
	for _, m := range mods {
		if m.Shape == "folder" || m.Shape == "news" {
			continue
		}
		st := store.GetState(m.Project, m.Name)
		if !force && !store.Due(m, st, time.Now()) {
			continue
		}
		k := workerDedupeKeyWithState(m, st)
		limit := envelope.Ceilings(m.Project).BytesPerFetch
		if limit > keyLimits[k] {
			keyLimits[k] = limit
		}
	}
	type got struct {
		resp fetch.WorkerResponse
		err  error
	}
	cache := map[string]got{}
	for _, m := range mods {
		st := store.GetState(m.Project, m.Name)
		if m.Shape == "news" && st.NextAttempt.After(time.Now()) {
			failures = append(failures, fmt.Errorf("%s/%s: retry deferred until %s", m.Project, m.Name, st.NextAttempt.Format(time.RFC3339)))
			continue
		}
		if !force && !store.Due(m, st, time.Now()) {
			continue
		}
		var changed bool
		var err error
		if m.Shape == "folder" || m.Shape == "news" {
			changed, err = fetchOne(m)
		} else {
			k := workerDedupeKeyWithState(m, st)
			g, ok := cache[k]
			if !ok {
				g.resp, g.err = runFetchWorker(context.Background(), workerReqForModuleWithState(m, keyLimits[k], st))
				cache[k] = g
			}
			modLimit := envelope.Ceilings(m.Project).BytesPerFetch
			err = g.err
			if err == nil && !g.resp.NotModified && modLimit > 0 {
				if g.resp.RawBytes > modLimit {
					err = fmt.Errorf("%s: body exceeds bytes_per_fetch limit (%d bytes)", m.Source, modLimit)
				} else {
					for _, f := range g.resp.Files {
						if len(f.Content) > modLimit {
							err = fmt.Errorf("%s: body exceeds bytes_per_fetch limit (%d bytes)", m.Source, modLimit)
							break
						}
					}
				}
			}
			if err != nil {
				store.RecordAttempt(m.Project, m.Name, err)
			} else if g.resp.NotModified {
				if touchErr := store.TouchNotModified(m.Project, m.Name, g.resp.ETag, g.resp.LastModified); touchErr != nil {
					err = touchErr
					store.RecordAttempt(m.Project, m.Name, err)
				}
			} else {
				changed, err = store.PutFilesWithValidators(m.Project, m.Name, g.resp.ToStoreFiles(), g.resp.ETag, g.resp.LastModified)
			}
		}
		switch {
		case err != nil:
			failures = append(failures, fmt.Errorf("%s/%s: %w", m.Project, m.Name, err))
			fmt.Fprintf(os.Stderr, "%s/%s: error: %v\n", m.Project, m.Name, err)
		case changed:
			fmt.Fprintf(os.Stderr, "%s/%s: fetched, changed\n", m.Project, m.Name)
		default:
			fmt.Fprintf(os.Stderr, "%s/%s: fetched, same\n", m.Project, m.Name)
		}
	}
	return errors.Join(failures...)
}

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	if cmd == "fetch-worker" {
		if err := fetchWorkerCommand(); err != nil {
			fmt.Fprintln(os.Stderr, "fetch-worker:", err)
			os.Exit(1)
		}
		return
	}
	if cmd == "discover-worker" {
		if err := discoverWorkerCommand(); err != nil {
			fmt.Fprintln(os.Stderr, "discover-worker:", err)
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
		_ = fs.Parse(args)
		scope := ""
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "project" {
				scope = *project
			}
		})
		if err := fetchDue(scope, *force); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "daemon":
		defTick := 10 * time.Second
		if v, err := time.ParseDuration(os.Getenv("TIDED_TICK")); err == nil && v > 0 {
			defTick = v
		}
		tick := fs.Duration("tick", defTick, "how often to check schedules ($TIDED_TICK sets the default)")
		_ = fs.Parse(args)
		scope := ""
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "project" {
				scope = *project
			}
		})
		fmt.Fprintf(os.Stderr, "tided daemon: projects %q, tick %s, store %s\n", scope, *tick, store.Root())
		_ = os.MkdirAll(store.Root(), 0o755)
		_ = os.WriteFile(pidFile(scope), []byte(strconv.Itoa(os.Getpid())), 0o644)
		for {
			if scope == "" {
				if err := upkeep.Tick(store.Root()); err != nil {
					fmt.Fprintln(os.Stderr, "upkeep:", err)
				}
			}
			fetchDue(scope, false)
			time.Sleep(*tick)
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
			if n := len(st.Errors); n > 0 {
				errs = fmt.Sprintf("  (%d errors: %s)", n, st.Errors[n-1])
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s%s\n", m.Project, m.Name, m.Shape, m.Schedule, last, state, st.Versions, chg, errs)
		}
		w.Flush()
	case "read":
		start := fs.Int("start", 0, "byte offset")
		maxBytes := fs.Int("max-bytes", 0, "most bytes to return (the project's bytes_per_read at most)")
		harness := fs.String("harness", "cli", "harness name the read is charged to")
		path := fs.String("path", "", "one stored path (news defaults to its index; folders default to joined content)")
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
		var content []byte
		var mime string
		uri := "tided://" + m.Project + "/" + m.Name + "/" + store.Path
		if *path != "" {
			content, mime, err = store.LatestPath(m.Project, m.Name, *path)
			uri = "tided://" + m.Project + "/" + m.Name + "/" + *path
		} else {
			content, mime, err = store.Latest(m.Project, m.Name)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(envelope.ReadWithMeta(uri, m, content, mime, *start, *maxBytes, *harness).JSON())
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
		_ = fs.Parse(args)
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
		fetchErr := fetchDue(m.Project.Name, false)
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
	case "mcp":
		_ = fs.Parse(args)
		applyManifest()
		if err := mcpserver.Run(context.Background(), *project); err != nil {
			fmt.Fprintln(os.Stderr, "mcp:", err)
			os.Exit(1)
		}
	default:
		fmt.Print(usage)
		os.Exit(2)
	}
}
