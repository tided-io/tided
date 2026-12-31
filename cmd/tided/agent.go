package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/attach"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/store"
	"github.com/tided-io/tided/skills"
)

// `tided agent` connects TIDED to agent harnesses (docs/design/agent-attach.md §3.6-§3.8).

const agentUsage = `tided agent — connect TIDED to Claude Code, Codex and Antigravity

  tided agent install   claude|codex|antigravity|all [-scope user|project] [-dir DIR] [-fetch] [-fetch-allow HOSTS | -fetch-driver NAME]
                        [-default-project P] [-skills=true] [-hook] [-bin PATH] [-dry-run]
  tided agent uninstall claude|codex|antigravity|all [-scope user|project] [-dir DIR] [-dry-run]
  tided agent status    [-scope user|project] [-dir DIR]
  tided agent rules     [-file PATH] [-remove] [-dry-run]    print the block for AGENTS.md, CLAUDE.md or GEMINI.md, or write it between markers
  tided agent hook                                           Claude Code hook: after a blocked curl or wget, name the TIDED call to make

Every write prints its diff first, keeps the file as it was beside it, and changes TIDED's own entry only.
`

// claudeCommand runs Claude Code's own CLI for the user-level registration.
type claudeCommand struct{}

func (claudeCommand) Available() bool {
	_, err := exec.LookPath("claude")
	return err == nil
}

func (claudeCommand) Run(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "claude", args...).CombinedOutput()
	return string(out), err
}

// agentBin is the command a harness is told to run. A registration checked into a project names
// `tided` when PATH resolves that to this binary, so it works on a colleague's machine; a
// user-level one names the path PATH resolves, which is a package manager's stable link.
// Otherwise it is this binary's own path.
func agentBin(scope string) string {
	self, err := os.Executable()
	if err != nil {
		return "tided"
	}
	resolvedSelf := self
	if r, err := filepath.EvalSymlinks(self); err == nil {
		resolvedSelf = r
	}
	if onPath, err := exec.LookPath("tided"); err == nil {
		if abs, err := filepath.Abs(onPath); err == nil {
			onPath = abs
		}
		if r, err := filepath.EvalSymlinks(onPath); err == nil && r == resolvedSelf {
			if scope == "project" {
				return "tided"
			}
			return onPath
		}
	}
	return self
}

func shippedSkills() []attach.SkillFile {
	var out []attach.SkillFile
	for _, s := range skills.All() {
		out = append(out, attach.SkillFile{Name: s.Name, Content: s.Content})
	}
	return out
}

// splitLeading takes a leading word that is not a flag off args.
func splitLeading(args []string) (word string, rest []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

func harnessList(name string) ([]string, error) {
	if name == "all" {
		return attach.Harnesses, nil
	}
	for _, h := range attach.Harnesses {
		if h == name {
			return []string{name}, nil
		}
	}
	return nil, fmt.Errorf("harness %q: want claude, codex, antigravity or all", name)
}

func runAgent(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	sub, rest := splitLeading(args)
	switch sub {
	case "hook":
		attach.Hook(stdin, stdout, attach.HookDeps{ThinShell: fetch.IsThinShellDocument, Bin: agentBin("project")})
		return 0 // a hook answers or stays silent; it has no failing exit
	case "rules":
		return runAgentRules(rest, stdout, stderr)
	case "install", "uninstall", "status":
		return runAgentInstall(sub, rest, stdout, stderr)
	}
	fmt.Fprint(stderr, agentUsage)
	return 2
}

func runAgentRules(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("agent rules", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("file", "", "instruction file to write the block into, between <!-- tided:begin --> and <!-- tided:end -->")
	remove := fs.Bool("remove", false, "with -file: take the block out")
	dryRun := fs.Bool("dry-run", false, "with -file: print the diff and write nothing")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return 2
	}
	if *file == "" {
		if *remove || *dryRun {
			fmt.Fprintln(stderr, "agent rules: -remove and -dry-run apply with -file")
			return 2
		}
		fmt.Fprint(stdout, attach.Rules)
		return 0
	}
	rep := attach.EditRules(*file, *remove, attach.Options{DryRun: *dryRun, Out: stdout})
	if rep.LeftAlone+rep.Failed > 0 {
		return 1
	}
	return 0
}

func runAgentInstall(sub string, args []string, stdout, stderr io.Writer) int {
	name, rest := splitLeading(args)
	fs := flag.NewFlagSet("agent "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	scope := fs.String("scope", "user", "user: for every project of this user; project: files in -dir, to check in")
	dir := fs.String("dir", "", "with -scope project: the project directory (default: the working directory)")
	dryRun := fs.Bool("dry-run", false, "print every diff and command and change nothing")
	var fetchOn, hook *bool
	var fetchAllow, fetchDriver, defaultProject, bin *string
	withSkills := new(bool)
	*withSkills = true
	if sub == "install" {
		fetchOn = fs.Bool("fetch", false, "register the server with -fetch: the tided_fetch tool, an outbound channel the agent can use (DR-012)")
		fetchAllow = fs.String("fetch-allow", "", "with -fetch: comma-separated hosts the tool may request")
		fetchDriver = fs.String("fetch-driver", "", "with -fetch: read every page with this browser (chrome, browser, cdp, playwright, or another installed driver)")
		defaultProject = fs.String("default-project", "", "project to serve where no tided.toml is found")
		withSkills = fs.Bool("skills", true, "write the tided-fetch and tided-discover skills")
		hook = fs.Bool("hook", false, "Claude Code: after a blocked curl or wget, add one line naming the TIDED call")
		bin = fs.String("bin", "", "command the harness runs (default: tided as PATH resolves it, else this binary's path)")
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if name == "" {
		name, rest = splitLeading(fs.Args())
	} else {
		rest = fs.Args()
	}
	if len(rest) > 0 {
		fmt.Fprintf(stderr, "agent %s: unexpected argument %q\n", sub, rest[0])
		return 2
	}
	if sub == "status" && name == "" {
		name = "all"
	}
	harnesses, err := harnessList(name)
	if err != nil {
		fmt.Fprintf(stderr, "agent %s: %v\n", sub, err)
		return 2
	}
	o := attach.Options{Scope: *scope, DryRun: *dryRun, Out: stdout, Getenv: os.Getenv, Claude: claudeCommand{}, Skills: shippedSkills()}
	switch *scope {
	case "user":
		if *dir != "" {
			fmt.Fprintf(stderr, "agent %s: -dir applies with -scope project\n", sub)
			return 2
		}
		home, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintf(stderr, "agent %s: %v\n", sub, err)
			return 2
		}
		o.Home = home
	case "project":
		o.Dir = *dir
		if o.Dir == "" {
			o.Dir, _ = os.Getwd()
		}
		abs, err := filepath.Abs(o.Dir)
		if err != nil {
			fmt.Fprintf(stderr, "agent %s: %v\n", sub, err)
			return 2
		}
		if info, err := os.Stat(abs); err != nil || !info.IsDir() {
			fmt.Fprintf(stderr, "agent %s: -dir %s: want a directory that exists\n", sub, abs)
			return 2
		}
		o.Dir = abs
	default:
		fmt.Fprintf(stderr, "agent %s: -scope %q: want user or project\n", sub, *scope)
		return 2
	}
	if sub == "install" {
		serverArgs, err := agentServerArgs(*fetchOn, *fetchAllow, strings.TrimSpace(*fetchDriver), *defaultProject)
		if err != nil {
			fmt.Fprintf(stderr, "agent install: %v\n", err)
			return 2
		}
		o.Args, o.Hook, o.Bin = serverArgs, *hook, *bin
		if o.Bin == "" {
			o.Bin = agentBin(*scope)
		}
		if !*withSkills {
			o.Skills = nil
		}
	}
	var total attach.Report
	for _, h := range harnesses {
		switch sub {
		case "install":
			if name == "all" && h == "codex" && *scope == "project" {
				fmt.Fprintln(stdout, "codex: reads one user-level file; run `tided agent install codex` for it")
				continue
			}
			total = total.Add(attach.Install(h, o))
		case "uninstall":
			if name == "all" && h == "codex" && *scope == "project" {
				continue
			}
			total = total.Add(attach.Uninstall(h, o))
		case "status":
			attach.Status(h, o)
		}
	}
	if sub == "install" && *fetchOn && total.Changed > 0 {
		fmt.Fprintln(stdout, "note: with -fetch the server has a tool that makes outbound requests. It is bounded per call and per day, and -fetch-allow limits it to hosts you name.")
		if name := browserVariable(strings.TrimSpace(*fetchDriver)); name != "" {
			fmt.Fprintf(stdout, "note: the browser was found through %s, which is set in this shell. The server looks there only where the harness sets that variable for it as well.\n", name)
		}
	}
	if total.LeftAlone+total.Failed > 0 {
		return 1
	}
	return 0
}

// agentServerArgs builds the arguments of the registered server and checks them the way
// `tided mcp` will, so a registration that could not start is refused here.
func agentServerArgs(fetchOn bool, allow, driver, defaultProject string) ([]string, error) {
	args := []string{"mcp"}
	if allow != "" && !fetchOn {
		return nil, errors.New("-fetch-allow applies with -fetch")
	}
	if driver != "" && !fetchOn {
		return nil, errors.New("-fetch-driver applies with -fetch")
	}
	if driver != "" && allow != "" {
		return nil, errors.New("-fetch-driver applies without -fetch-allow: a browser cannot be held to a host list")
	}
	if fetchOn {
		args = append(args, "-fetch")
		if allow != "" {
			if _, err := fetch.ParseHostList(allow); err != nil {
				return nil, fmt.Errorf("-fetch-allow: %w", err)
			}
			args = append(args, "-fetch-allow", allow)
		}
		if driver != "" {
			if err := checkFetchDriver(driver); err != nil {
				return nil, fmt.Errorf("-fetch-driver: %w", err)
			}
			if err := browserCanRun(driver); err != nil {
				return nil, fmt.Errorf("-fetch-driver: %w", err)
			}
			args = append(args, "-fetch-driver", driver)
		}
	}
	if defaultProject != "" {
		if err := store.ValidateIdent(defaultProject); err != nil {
			return nil, fmt.Errorf("-default-project: %w", err)
		}
		args = append(args, "-default-project", defaultProject)
	}
	return args, nil
}

// browserVariable names the environment variable that says where a server's one browser is, or ""
// when none does.
func browserVariable(driver string) string {
	name := ""
	switch driver {
	case "":
	case "chrome":
		name = "TIDED_BROWSER"
	default:
		name = fetch.DriverEnvVar(driver)
	}
	if strings.TrimSpace(os.Getenv(name)) == "" {
		return ""
	}
	return name
}

// browserCanRun reports whether a browser a server is to use is on this machine. It is asked while
// the person who installs is there to read the answer.
func browserCanRun(driver string) error {
	if driver == "chrome" {
		_, err := fetch.FindBrowser("")
		return err
	}
	_, err := fetch.ResolveExternalDriver(driver)
	return err
}
