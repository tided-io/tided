package attach

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var testSkills = []SkillFile{{Name: "tided-fetch", Content: []byte("---\nname: tided-fetch\n---\nbody\n")}}

type fakeClaude struct {
	available bool
	fail      bool
	ran       [][]string
}

func (f *fakeClaude) Available() bool { return f.available }
func (f *fakeClaude) Run(args ...string) (string, error) {
	f.ran = append(f.ran, args)
	if f.fail {
		return "boom", errors.New("exit status 1")
	}
	return "", nil
}

func options(t *testing.T, scope string) (Options, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	root := t.TempDir()
	o := Options{
		Scope: scope, Home: filepath.Join(root, "home"), Dir: filepath.Join(root, "proj"),
		Bin: "/opt/bin/tided", Args: []string{"mcp", "-default-project", "notes"},
		Skills: testSkills, Out: &out, Getenv: func(string) string { return "" },
	}
	for _, d := range []string{o.Home, o.Dir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return o, &out
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// tree lists every file under root with its content, to prove a run wrote nothing.
func tree(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			data, _ := os.ReadFile(path)
			b.WriteString(path + "\x00" + string(data) + "\x00")
		}
		return nil
	})
	return b.String()
}

func TestProjectInstallWritesItsOwnEntriesAndTakesThemOutAgain(t *testing.T) {
	o, out := options(t, "project")
	o.Hook = true
	mcp := filepath.Join(o.Dir, ".mcp.json")
	settings := filepath.Join(o.Dir, ".claude", "settings.json")
	mcpWas := "{\n  \"mcpServers\": {\n    \"other\": {\"command\": \"x\", \"env\": {\"TOKEN\": \"s3cret-value\"}}\n  }\n}\n"
	settingsWas := "{\n  \"hooks\": {\n    \"PostToolUse\": [\n      {\"matcher\": \"Edit\", \"hooks\": [{\"type\": \"command\", \"command\": \"fmt --key s3cret-value\"}]}\n    ]\n  }\n}\n"
	write(t, mcp, mcpWas)
	write(t, settings, settingsWas)

	dry := o
	dry.DryRun = true
	before := tree(t, o.Dir)
	if rep := Install("claude", dry); rep.Changed != 3 || rep.LeftAlone+rep.Failed != 0 {
		t.Fatalf("dry run report = %+v\n%s", rep, out)
	}
	if tree(t, o.Dir) != before {
		t.Fatal("a dry run wrote something")
	}
	if strings.Contains(out.String(), "s3cret-value") {
		t.Fatalf("the output shows another entry's secret:\n%s", out)
	}
	out.Reset()

	if rep := Install("claude", o); rep.Changed != 3 || rep.LeftAlone+rep.Failed != 0 {
		t.Fatalf("install report = %+v\n%s", rep, out)
	}
	if strings.Contains(out.String(), "s3cret-value") {
		t.Fatalf("the output shows another entry's secret:\n%s", out)
	}
	if got := read(t, mcp); !strings.Contains(got, `"command": "/opt/bin/tided"`) || !strings.Contains(got, `"other": {"command": "x", "env": {"TOKEN": "s3cret-value"}}`) {
		t.Fatalf(".mcp.json:\n%s", got)
	}
	if !HasHooks([]byte(read(t, settings)), HookEvents) || !strings.Contains(read(t, settings), "fmt --key s3cret-value") {
		t.Fatalf("settings.json:\n%s", read(t, settings))
	}
	skill := filepath.Join(o.Dir, ".claude", "skills", "tided-fetch", "SKILL.md")
	if read(t, skill) != string(testSkills[0].Content) {
		t.Fatal("the skill was not written")
	}
	backups, _ := filepath.Glob(mcp + ".tided-bak-*")
	if len(backups) != 1 || read(t, backups[0]) != mcpWas {
		t.Fatalf("backup of .mcp.json: %v", backups)
	}

	out.Reset()
	installed := tree(t, o.Dir)
	if rep := Install("claude", o); rep.Changed != 0 || rep.Unchanged != 3 || rep.LeftAlone+rep.Failed != 0 {
		t.Fatalf("second run report = %+v\n%s", rep, out)
	}
	if tree(t, o.Dir) != installed {
		t.Fatal("a second run wrote something")
	}

	if rep := Uninstall("claude", o); rep.Changed != 3 || rep.LeftAlone+rep.Failed != 0 {
		t.Fatalf("uninstall report = %+v\n%s", rep, out)
	}
	if read(t, mcp) != mcpWas {
		t.Fatalf(".mcp.json after uninstall:\n%s", read(t, mcp))
	}
	if got := read(t, settings); strings.Contains(got, "agent hook") || !strings.Contains(got, "fmt --key s3cret-value") {
		t.Fatalf("settings.json after uninstall:\n%s", got)
	}
	if _, err := os.Stat(filepath.Dir(skill)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the skill directory stayed: %v", err)
	}
	// The first backup still holds the file as it was before TIDED touched it.
	if read(t, backups[0]) != mcpWas {
		t.Fatal("a later run wrote over the first backup")
	}
	if all, _ := filepath.Glob(mcp + ".tided-bak-*"); len(all) != 2 {
		t.Fatalf("backups of .mcp.json: %v", all)
	}
}

func TestCodexInstallWritesItsOwnTableAndTakesItOutAgain(t *testing.T) {
	o, out := options(t, "user")
	o.Bin = `/opt/my "tools"/tided`
	config := filepath.Join(o.Home, ".codex", "config.toml")
	was := "model = \"x\"\n\n[mcp_servers.other]\ncommand = \"o\"\nenv = { TOKEN = \"s3cret-value\" }\n"
	write(t, config, was)
	if rep := Install("codex", o); rep.Changed != 2 || rep.LeftAlone+rep.Failed != 0 {
		t.Fatalf("report = %+v\n%s", rep, out)
	}
	got := read(t, config)
	if !strings.HasPrefix(got, was) || strings.Contains(out.String(), "s3cret-value") {
		t.Fatalf("config.toml or output:\n%s\n%s", got, out)
	}
	if own, present := codexEntry([]byte(got)); !present || own.Command != o.Bin || strings.Join(own.Args, " ") != "mcp -default-project notes" {
		t.Fatalf("TIDED's entry reads as %+v (present: %v)\n%s", own, present, got)
	}
	if read(t, filepath.Join(o.Home, ".codex", "skills", "tided-fetch", "SKILL.md")) == "" {
		t.Fatal("skill missing")
	}
	if rep := Install("codex", o); rep.Changed != 0 || rep.Unchanged != 2 {
		t.Fatalf("second run = %+v", rep)
	}
	if rep := Uninstall("codex", o); rep.Changed != 2 || rep.LeftAlone+rep.Failed != 0 {
		t.Fatalf("uninstall = %+v\n%s", rep, out)
	}
	if read(t, config) != was {
		t.Fatalf("config.toml after uninstall:\n%q", read(t, config))
	}

	// An entry of TIDED's name written without a table header, a file that does not parse, a
	// value that is not a table, and a project scope Codex does not have are each left alone.
	for name, content := range map[string]string{
		"dotted key":  "mcp_servers.tided.command = \"mine\"\n",
		"inline":      "[mcp_servers]\ntided = { command = \"mine\" }\n",
		"not TOML":    "model = \n[[[\n",
		"not a table": "mcp_servers = 3\n",
	} {
		write(t, config, content)
		out.Reset()
		if rep := Install("codex", Options{Scope: "user", Home: o.Home, Bin: o.Bin, Args: o.Args, Out: out}); rep.LeftAlone != 1 || rep.Changed != 0 {
			t.Errorf("%s: report = %+v\n%s", name, rep, out)
		}
		if read(t, config) != content {
			t.Errorf("%s: the file changed", name)
		}
	}
	if rep := Install("codex", Options{Scope: "project", Dir: o.Dir, Bin: o.Bin, Args: o.Args, Out: out}); rep.LeftAlone != 1 {
		t.Errorf("project scope: %+v", rep)
	}
	// CODEX_HOME moves the directory.
	moved := filepath.Join(o.Home, "elsewhere")
	o.Getenv = func(k string) string {
		if k == "CODEX_HOME" {
			return moved
		}
		return ""
	}
	if rep := Install("codex", o); rep.Changed != 2 {
		t.Fatalf("CODEX_HOME: %+v", rep)
	}
	if !strings.Contains(read(t, filepath.Join(moved, "config.toml")), "[mcp_servers.tided]") {
		t.Fatal("CODEX_HOME was not used")
	}
}

// A server the person switched off in Codex's file stays off, and the install and the status say
// so.
func TestCodexInstallLeavesAServerSwitchedOff(t *testing.T) {
	const off = "switched off"
	o, out := options(t, "user")
	config := filepath.Join(o.Home, ".codex", "config.toml")
	install := func() string {
		t.Helper()
		out.Reset()
		if rep := Install("codex", o); rep.LeftAlone+rep.Failed != 0 {
			t.Fatalf("report = %+v\n%s", rep, out)
		}
		return out.String()
	}
	if said := install(); strings.Contains(said, off) {
		t.Errorf("the first install:\n%s", said)
	}
	write(t, config, strings.Replace(read(t, config), "command = ", "enabled = false\ncommand = ", 1))
	if said := install(); !strings.Contains(said, off) || !strings.Contains(said, "unchanged") {
		t.Errorf("the same registration, switched off:\n%s", said)
	}
	o.Bin = "/elsewhere/tided"
	if said := install(); !strings.Contains(said, off) || !strings.Contains(read(t, config), "enabled = false\n") {
		t.Errorf("another registration, switched off:\n%s\n%s", said, read(t, config))
	}
	out.Reset()
	if Status("codex", o); !strings.Contains(out.String(), "registration: present, switched off") {
		t.Errorf("status of a server that is switched off:\n%s", out)
	}
	write(t, config, strings.Replace(read(t, config), "enabled = false\n", "enabled = true\n", 1))
	out.Reset()
	if Status("codex", o); !strings.Contains(out.String(), "registration: present (") {
		t.Errorf("status of a server that is switched on:\n%s", out)
	}
}

// What another server's entry says is not TIDED's to judge: the status finds its own beside values
// of a type Codex does not take.
func TestCodexStatusReadsPastAnotherServersMistake(t *testing.T) {
	o, out := options(t, "user")
	if rep := Install("codex", o); rep.LeftAlone+rep.Failed != 0 {
		t.Fatalf("report = %+v\n%s", rep, out)
	}
	config := filepath.Join(o.Home, ".codex", "config.toml")
	was := read(t, config)
	for _, entry := range []string{
		"command = \"gh\"\nenabled = \"no\"\n",
		"command = [\"npx\", \"gh\"]\n",
		"command = \"gh\"\nargs = \"stdio\"\n",
	} {
		write(t, config, was+"\n[mcp_servers.github]\n"+entry)
		out.Reset()
		if Status("codex", o); !strings.Contains(out.String(), "registration: present (") {
			t.Errorf("status beside another server's\n%s%s", entry, out)
		}
	}
	write(t, config, "[mcp_servers]\ngithub = \"gh\"\n\n"+was)
	out.Reset()
	if Status("codex", o); !strings.Contains(out.String(), "registration: present (") {
		t.Errorf("status beside a server written as a string:\n%s", out)
	}
	// A mistake in TIDED's own entry is no registration.
	write(t, config, strings.Replace(was, "args = [", "args = \"mcp\" # [", 1))
	out.Reset()
	if Status("codex", o); !strings.Contains(out.String(), "registration: absent") {
		t.Errorf("status of an entry Codex cannot read:\n%s\n%s", out, read(t, config))
	}
}

// The note on Codex's questions belongs to a run that wrote Codex's file: not to a dry run, and
// not to one that only brought a skill up to date.
func TestCodexInstallSaysThatCodexMayAsk(t *testing.T) {
	const asks = "Codex may ask you before it runs a TIDED tool"
	o, out := options(t, "user")
	dry := o
	dry.DryRun = true
	if Install("codex", dry); strings.Contains(out.String(), asks) {
		t.Errorf("a dry run says what Codex will do with a file it did not write:\n%s", out)
	}
	out.Reset()
	if Install("codex", o); strings.Count(out.String(), asks) != 1 {
		t.Errorf("the first install:\n%s", out)
	}
	write(t, filepath.Join(o.Home, ".codex", "skills", "tided-fetch", "SKILL.md"), "older\n")
	out.Reset()
	if rep := Install("codex", o); strings.Contains(out.String(), asks) || rep.Changed+rep.Unchanged+rep.LeftAlone == 0 {
		t.Errorf("an install that left Codex's file as it was: %+v\n%s", rep, out)
	}
}

func TestClaudeUserRegistrationGoesThroughItsOwnCommand(t *testing.T) {
	o, out := options(t, "user")
	claude := &fakeClaude{available: true}
	o.Claude = claude
	state := filepath.Join(o.Home, ".claude.json")
	write(t, state, `{"numStartups": 3, "mcpServers": {"other": {"command": "x"}}}`)
	stateWas := read(t, state)

	if rep := Install("claude", o); rep.Changed != 2 || rep.LeftAlone+rep.Failed != 0 {
		t.Fatalf("report = %+v\n%s", rep, out)
	}
	want := "mcp add --scope user tided -- /opt/bin/tided mcp -default-project notes"
	if len(claude.ran) != 1 || strings.Join(claude.ran[0], " ") != want {
		t.Fatalf("ran %v", claude.ran)
	}
	if read(t, state) != stateWas {
		t.Fatal("the installer wrote Claude Code's state file itself")
	}
	if read(t, filepath.Join(o.Home, ".claude", "skills", "tided-fetch", "SKILL.md")) == "" {
		t.Fatal("skill missing")
	}

	// Registered as asked: nothing is run. Registered differently: removed, then added.
	write(t, state, `{"mcpServers": {"tided": {"type": "stdio", "command": "/opt/bin/tided", "args": ["mcp", "-default-project", "notes"], "env": {}}}}`)
	claude.ran = nil
	if rep := Install("claude", o); rep.Changed != 0 || rep.Unchanged != 2 || len(claude.ran) != 0 {
		t.Fatalf("same registration: %+v ran %v", rep, claude.ran)
	}
	o.Args = []string{"mcp", "-fetch"}
	if rep := Install("claude", o); rep.Changed != 1 || len(claude.ran) != 2 || strings.Join(claude.ran[0], " ") != "mcp remove --scope user tided" ||
		strings.Join(claude.ran[1], " ") != "mcp add --scope user tided -- /opt/bin/tided mcp -fetch" {
		t.Fatalf("changed registration: %+v ran %v", rep, claude.ran)
	}
	claude.ran = nil
	if rep := Uninstall("claude", o); rep.Changed != 2 || len(claude.ran) != 1 || strings.Join(claude.ran[0], " ") != "mcp remove --scope user tided" {
		t.Fatalf("uninstall: %+v ran %v\n%s", rep, claude.ran, out)
	}

	// A dry run prints the command and runs nothing; a missing command and a failing one are
	// reported and counted.
	write(t, state, `{}`)
	claude.ran = nil
	dry := o
	dry.DryRun, dry.Skills = true, nil
	out.Reset()
	if rep := Install("claude", dry); rep.Changed != 1 || len(claude.ran) != 0 || !strings.Contains(out.String(), "claude mcp add --scope user tided -- /opt/bin/tided mcp -fetch") {
		t.Fatalf("dry run: %+v ran %v\n%s", rep, claude.ran, out)
	}
	missing := o
	missing.Claude, missing.Skills = &fakeClaude{}, nil
	if rep := Install("claude", missing); rep.LeftAlone != 1 || rep.Changed != 0 {
		t.Fatalf("claude not on PATH: %+v", rep)
	}
	failing := o
	failing.Claude, failing.Skills = &fakeClaude{available: true, fail: true}, nil
	if rep := Install("claude", failing); rep.Failed != 1 || rep.Changed != 0 {
		t.Fatalf("claude failing: %+v", rep)
	}
	// CLAUDE_CONFIG_DIR moves the state file, the skills and the settings.
	custom := filepath.Join(o.Home, "cc")
	write(t, filepath.Join(custom, ".claude.json"), `{"mcpServers": {"tided": {"command": "/opt/bin/tided", "args": ["mcp", "-fetch"]}}}`)
	o.Getenv = func(k string) string {
		if k == "CLAUDE_CONFIG_DIR" {
			return custom
		}
		return ""
	}
	o.Hook = true
	if rep := Install("claude", o); rep.Changed != 2 || rep.Unchanged != 1 {
		t.Fatalf("CLAUDE_CONFIG_DIR: %+v\n%s", rep, out)
	}
	if !HasHooks([]byte(read(t, filepath.Join(custom, "settings.json"))), HookEvents) || read(t, filepath.Join(custom, "skills", "tided-fetch", "SKILL.md")) == "" {
		t.Fatal("CLAUDE_CONFIG_DIR was not used")
	}
}

func TestAntigravityAndSkillRules(t *testing.T) {
	o, out := options(t, "user")
	config := filepath.Join(o.Home, ".gemini", "config", "mcp_config.json")
	if rep := Install("antigravity", o); rep.Changed != 2 || rep.LeftAlone+rep.Failed != 0 {
		t.Fatalf("report = %+v\n%s", rep, out)
	}
	if info, err := os.Stat(config); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("a new user-level file is not private: %v", err)
	}
	if !strings.Contains(read(t, config), `"tided": {`) {
		t.Fatalf("mcp_config.json:\n%s", read(t, config))
	}
	skill := filepath.Join(o.Home, ".gemini", "config", "skills", "tided-fetch", "SKILL.md")

	// A skill the user edited is replaced on install with a backup, and stays on uninstall.
	write(t, skill, "my own notes\n")
	if rep := Install("antigravity", o); rep.Changed != 1 || rep.Unchanged != 1 {
		t.Fatalf("install over an edited skill: %+v\n%s", rep, out)
	}
	if backups, _ := filepath.Glob(skill + ".tided-bak-*"); len(backups) != 1 || read(t, backups[0]) != "my own notes\n" {
		t.Fatalf("backup of the skill: %v", backups)
	}
	write(t, skill, "edited again\n")
	if rep := Uninstall("antigravity", o); rep.LeftAlone != 1 || rep.Changed != 1 || read(t, skill) != "edited again\n" {
		t.Fatalf("uninstall with an edited skill: %+v\n%s", rep, out)
	}

	// A skill directory that is a link is left as it is, and counted.
	elsewhere := filepath.Join(o.Home, "method", "tided-fetch")
	write(t, filepath.Join(elsewhere, "SKILL.md"), "kept elsewhere\n")
	if err := os.RemoveAll(filepath.Dir(skill)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Dir(skill)); err != nil {
		t.Skip("no symlinks here")
	}
	if rep := Install("antigravity", o); rep.LeftAlone != 1 || read(t, filepath.Join(elsewhere, "SKILL.md")) != "kept elsewhere\n" {
		t.Fatalf("linked skill: %+v\n%s", rep, out)
	}
	if rep := Uninstall("antigravity", o); rep.LeftAlone+rep.Failed != 0 || read(t, filepath.Join(elsewhere, "SKILL.md")) != "kept elsewhere\n" {
		t.Fatalf("uninstall with a linked skill: %+v", rep)
	}
	// The skill already in the directory the harness also reads is not written a second time.
	if err := os.Remove(filepath.Dir(skill)); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(o.Home, ".agents", "skills", "tided-fetch", "SKILL.md"), "shared\n")
	if rep := Install("antigravity", o); rep.Changed != 1 || rep.Unchanged != 1 {
		t.Fatalf("shared skill directory: %+v\n%s", rep, out)
	}
	if _, err := os.Stat(skill); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the skill was written a second time")
	}

	// Project scope uses the workspace files.
	p, _ := options(t, "project")
	if rep := Install("antigravity", p); rep.Changed != 2 {
		t.Fatalf("project: %+v", rep)
	}
	if info, err := os.Stat(filepath.Join(p.Dir, ".agents", "mcp_config.json")); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("project file: %v", err)
	}
	if read(t, filepath.Join(p.Dir, ".agents", "skills", "tided-fetch", "SKILL.md")) == "" {
		t.Fatal("project skill missing")
	}
}

func TestFilesThatAreNotUnderstoodAreCountedAndKept(t *testing.T) {
	o, out := options(t, "project")
	o.Hook, o.Skills = true, nil
	mcp := filepath.Join(o.Dir, ".mcp.json")
	settings := filepath.Join(o.Dir, ".claude", "settings.json")
	write(t, mcp, "{\n  // my servers\n  \"mcpServers\": {}\n}\n")
	write(t, settings, `{"hooks": []}`)
	before := tree(t, o.Dir)
	if rep := Install("claude", o); rep.LeftAlone != 2 || rep.Changed != 0 {
		t.Fatalf("report = %+v\n%s", rep, out)
	}
	if rep := Uninstall("claude", o); rep.LeftAlone != 2 || rep.Changed != 0 {
		t.Fatalf("uninstall report = %+v\n%s", rep, out)
	}
	if tree(t, o.Dir) != before {
		t.Fatal("a file that was not understood changed")
	}
	// The hook is known by its program name, so a binary of another name gets no hook.
	o.Bin = "/opt/bin/tided-nightly"
	if err := os.Remove(settings); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if rep := Install("claude", o); rep.LeftAlone != 2 || !strings.Contains(out.String(), "a file called tided") {
		t.Fatalf("hook with another program name: %+v\n%s", rep, out)
	}
	if rep := Install("nosuch", o); rep.LeftAlone != 1 {
		t.Fatalf("unknown harness: %+v", rep)
	}
}

func TestRulesBlockAndStatus(t *testing.T) {
	o, out := options(t, "project")
	file := filepath.Join(o.Dir, "AGENTS.md")
	write(t, file, "# Project\n\nOur rules.\n")
	if rep := EditRules(file, false, o); rep.Changed != 1 {
		t.Fatalf("rules: %+v\n%s", rep, out)
	}
	got := read(t, file)
	if !strings.HasPrefix(got, "# Project\n\nOur rules.\n\n<!-- tided:begin -->\n## Reading web pages with TIDED\n") || !strings.HasSuffix(got, "<!-- tided:end -->\n") {
		t.Fatalf("AGENTS.md:\n%s", got)
	}
	if rep := EditRules(file, false, o); rep.Changed != 0 || rep.Unchanged != 1 {
		t.Fatalf("rules twice: %+v", rep)
	}
	if rep := EditRules(file, true, o); rep.Changed != 1 || read(t, file) != "# Project\n\nOur rules.\n" {
		t.Fatalf("rules removed: %+v\n%q", rep, read(t, file))
	}

	out.Reset()
	Status("claude", o)
	if s := out.String(); !strings.Contains(s, "registration: absent") || !strings.Contains(s, "skill tided-fetch: absent") || !strings.Contains(s, "hook: absent") {
		t.Fatalf("status before:\n%s", s)
	}
	o.Hook = true
	Install("claude", o)
	out.Reset()
	Status("claude", o)
	if s := out.String(); !strings.Contains(s, "registration: present (/opt/bin/tided mcp -default-project notes)") || !strings.Contains(s, "skill tided-fetch: present\n") || !strings.Contains(s, "hook: present") {
		t.Fatalf("status after:\n%s", s)
	}
	out.Reset()
	Status("codex", o) // a scope Codex does not have prints nothing
	if out.Len() != 0 {
		t.Fatalf("status of codex at project scope: %s", out)
	}
}

func TestRulesTextSaysWhatToDo(t *testing.T) {
	if len(Rules) > 1500 || !strings.Contains(Rules, "tided fetch '<url>' -auto") || !strings.Contains(Rules, "tided_fetch") {
		t.Fatalf("rules text:\n%s", Rules)
	}
}

// A file the installer creates at user scope can come to hold another program's secret, so it is
// private from the start; a project file is one to check in.
func TestNewFilesTakeTheModeOfTheirScope(t *testing.T) {
	for scope, want := range map[string]os.FileMode{"user": 0o600, "project": 0o644} {
		o, out := options(t, scope)
		o.Hook, o.Claude = true, &fakeClaude{available: true}
		if rep := Install("claude", o); rep.Failed+rep.LeftAlone != 0 {
			t.Fatalf("%s: %+v\n%s", scope, rep, out)
		}
		settings := filepath.Join(o.Home, ".claude", "settings.json")
		if scope == "project" {
			settings = filepath.Join(o.Dir, ".claude", "settings.json")
		}
		fi, err := os.Stat(settings)
		if err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: settings.json mode %v err=%v, want %v", scope, fi.Mode().Perm(), err, want)
		}
	}
	o, _ := options(t, "user")
	Install("codex", o)
	if fi, err := os.Stat(filepath.Join(o.Home, ".codex", "config.toml")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("config.toml mode: %v %v", fi.Mode().Perm(), err)
	}
}
