package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/tided-io/tided/internal/attach"
	"github.com/tided-io/tided/internal/policy"
	"github.com/tided-io/tided/skills"
)

func agent(t *testing.T, stdin string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = runAgent(args, strings.NewReader(stdin), &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestAgentCommandRefusesWhatItCannotDo(t *testing.T) {
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TIDED_DRIVER_HERE", self)
	for name, args := range map[string][]string{
		"no subcommand":                  {},
		"unknown subcommand":             {"connect"},
		"no harness":                     {"install"},
		"unknown harness":                {"install", "cursor"},
		"two harnesses":                  {"install", "claude", "codex"},
		"unknown scope":                  {"install", "claude", "-scope", "global"},
		"-dir at user scope":             {"install", "claude", "-dir", dir},
		"-dir that is missing":           {"install", "claude", "-scope", "project", "-dir", filepath.Join(dir, "nope")},
		"-fetch-allow without -fetch":    {"install", "claude", "-scope", "project", "-dir", dir, "-fetch-allow", "example.org"},
		"-fetch-driver without -fetch":   {"install", "claude", "-scope", "project", "-dir", dir, "-fetch-driver", "here"},
		"-fetch-driver with a host list": {"install", "claude", "-scope", "project", "-dir", dir, "-fetch", "-fetch-driver", "here", "-fetch-allow", "example.org"},
		"-fetch-driver with no browser":  {"install", "claude", "-scope", "project", "-dir", dir, "-fetch", "-fetch-driver", "http"},
		"a driver that is not installed": {"install", "claude", "-scope", "project", "-dir", dir, "-fetch", "-fetch-driver", "elsewhere"},
		"a host list that does not read": {"install", "claude", "-scope", "project", "-dir", dir, "-fetch", "-fetch-allow", "exa mple"},
		"a project name that is not one": {"install", "claude", "-scope", "project", "-dir", dir, "-default-project", "a/b"},
		"install flags on uninstall":     {"uninstall", "claude", "-fetch"},
		"rules -remove without -file":    {"rules", "-remove"},
		"rules with a stray word":        {"rules", "AGENTS.md"},
	} {
		if code, out, _ := agent(t, "", args...); code != 2 || out != "" {
			t.Errorf("%s: exit %d, stdout %q; want 2 and nothing written to stdout", name, code, out)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("a refused command wrote %v", entries)
	}
}

// "Always use this browser" is one flag of the installer. A browser that only a variable of this
// shell leads to is not there for a server that a harness starts without it, and the installer says so.
func TestAgentInstallWithOneBrowser(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	onPath := t.TempDir()
	for _, name := range []string{"tided-driver-here", "tided-driver-here.exe"} {
		if err := os.Symlink(self, filepath.Join(onPath, name)); err != nil {
			t.Skipf("no links here: %v", err)
		}
	}
	for _, tc := range []struct{ driver, variable, value, path string }{
		{"here", "TIDED_DRIVER_HERE", self, ""},
		{"here", "", "", onPath},
		{"chrome", "TIDED_BROWSER", self, ""},
	} {
		t.Setenv("TIDED_DRIVER_HERE", "")
		t.Setenv("PATH", tc.path)
		if tc.variable != "" {
			t.Setenv(tc.variable, tc.value)
		}
		dir := t.TempDir()
		code, out, _ := agent(t, "", "install", "claude", "-scope", "project", "-dir", dir, "-bin", "/opt/bin/tided", "-skills=false", "-fetch", "-fetch-driver", tc.driver)
		if code != 0 {
			t.Fatalf("%+v: exit %d\n%s", tc, code, out)
		}
		data, err := os.ReadFile(filepath.Join(dir, ".mcp.json"))
		if err != nil {
			t.Fatal(err)
		}
		if args := strings.Join(strings.Fields(string(data)), ""); !strings.Contains(args, `"args":["mcp","-fetch","-fetch-driver","`+tc.driver+`"]`) {
			t.Errorf("%+v: registration: %s", tc, data)
		}
		if said := strings.Contains(out, "found through "); said != (tc.variable != "") || !strings.Contains(out, tc.variable) {
			t.Errorf("%+v: the installer says\n%s", tc, out)
		}
	}
}

func TestAgentInstallAtProjectScope(t *testing.T) {
	dir := t.TempDir()
	code, out, _ := agent(t, "", "install", "all", "-scope", "project", "-dir", dir, "-bin", "/opt/bin/tided", "-dry-run")
	if code != 0 || !strings.Contains(out, "dry run: nothing written") || !strings.Contains(out, "codex: reads one user-level file") {
		t.Fatalf("dry run: exit %d\n%s", code, out)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("a dry run wrote %v", entries)
	}
	code, out, _ = agent(t, "", "install", "claude", "-scope", "project", "-dir", dir, "-bin", "/opt/bin/tided",
		"-hook", "-fetch", "-fetch-allow", "example.org,*.example.net", "-default-project", "notes")
	if code != 0 || !strings.Contains(out, "outbound requests") {
		t.Fatalf("install: exit %d\n%s", code, out)
	}
	var mcp struct {
		Servers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	data, err := os.ReadFile(filepath.Join(dir, ".mcp.json"))
	if err != nil || json.Unmarshal(data, &mcp) != nil {
		t.Fatalf(".mcp.json: %v\n%s", err, data)
	}
	if got := mcp.Servers["tided"]; got.Command != "/opt/bin/tided" || strings.Join(got.Args, " ") != "mcp -fetch -fetch-allow example.org,*.example.net -default-project notes" {
		t.Fatalf("registration = %+v", got)
	}
	for _, s := range skills.All() {
		if got, err := os.ReadFile(filepath.Join(dir, ".claude", "skills", s.Name, "SKILL.md")); err != nil || !bytes.Equal(got, s.Content) {
			t.Errorf("skill %s: %v", s.Name, err)
		}
	}
	if code, out, _ := agent(t, "", "status", "-scope", "project", "-dir", dir); code != 0 || !strings.Contains(out, "hook: present") || !strings.Contains(out, "skill tided-fetch: present\n") {
		t.Fatalf("status: exit %d\n%s", code, out)
	}
	if code, out, _ := agent(t, "", "install", "claude", "-scope", "project", "-dir", dir, "-bin", "/opt/bin/tided", "-skills=false"); code != 0 || strings.Contains(out, "skill") {
		t.Fatalf("-skills=false: exit %d\n%s", code, out)
	}
	if code, out, _ := agent(t, "", "uninstall", "all", "-scope", "project", "-dir", dir); code != 0 {
		t.Fatalf("uninstall: exit %d\n%s", code, out)
	}
	if code, out, _ := agent(t, "", "status", "-scope", "project", "-dir", dir); code != 0 || strings.Contains(out, "present") {
		t.Fatalf("status after uninstall: exit %d\n%s", code, out)
	}
	// Codex has no project scope, and asking for it alone is an answer of 1 with the reason.
	if code, out, _ := agent(t, "", "install", "codex", "-scope", "project", "-dir", dir); code != 1 || !strings.Contains(out, "-scope user") {
		t.Fatalf("codex at project scope: exit %d\n%s", code, out)
	}
}

func TestAgentInstallAtUserScopeStaysInsideTheHomeItIsGiven(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("PATH", t.TempDir()) // no claude command: the installer says so and runs nothing
	code, out, _ := agent(t, "", "install", "all", "-bin", "/opt/bin/tided")
	if code != 1 || !strings.Contains(out, "the claude command is not on PATH") {
		t.Fatalf("install: exit %d\n%s", code, out)
	}
	for _, file := range []string{".codex/config.toml", ".gemini/config/mcp_config.json", ".claude/skills/tided-fetch/SKILL.md", ".codex/skills/tided-fetch/SKILL.md", ".gemini/config/skills/tided-fetch/SKILL.md"} {
		if _, err := os.Stat(filepath.Join(home, file)); err != nil {
			t.Errorf("%s was not written: %v", file, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".claude.json")); err == nil {
		t.Error("the installer wrote Claude Code's state file itself")
	}
	const asks = "Codex may ask you before it runs a TIDED tool"
	if strings.Count(out, asks) != 1 {
		t.Errorf("the installer does not say once that Codex may ask first:\n%s", out)
	}
	if code, out, _ := agent(t, "", "install", "codex", "-bin", "/opt/bin/tided"); code != 0 || !strings.Contains(out, "unchanged") || strings.Contains(out, asks) {
		t.Errorf("a second run that changes nothing: exit %d\n%s", code, out)
	}
	if code, out, _ := agent(t, "", "status"); code != 0 || strings.Count(out, "registration: present") != 2 || !strings.Contains(out, "Claude Code (user):\n  registration: absent") {
		t.Fatalf("status: exit %d\n%s", code, out)
	}
	if code, out, _ := agent(t, "", "uninstall", "all"); code != 0 {
		t.Fatalf("uninstall: exit %d\n%s", code, out)
	}
	if code, out, _ := agent(t, "", "status"); code != 0 || strings.Contains(out, "present") {
		t.Fatalf("status after uninstall: exit %d\n%s", code, out)
	}
}

func TestAgentRulesAndHookCommands(t *testing.T) {
	if code, out, _ := agent(t, "", "rules"); code != 0 || out != attach.Rules {
		t.Fatalf("rules: exit %d\n%s", code, out)
	}
	file := filepath.Join(t.TempDir(), "AGENTS.md")
	if code, out, _ := agent(t, "", "rules", "-file", file, "-dry-run"); code != 0 || !strings.Contains(out, "dry run") {
		t.Fatalf("rules -dry-run: exit %d\n%s", code, out)
	}
	if _, err := os.Stat(file); err == nil {
		t.Fatal("a dry run wrote the file")
	}
	if code, _, _ := agent(t, "", "rules", "-file", file); code != 0 {
		t.Fatal("rules -file failed")
	}
	if data, _ := os.ReadFile(file); !strings.HasPrefix(string(data), "<!-- tided:begin -->\n") || !strings.Contains(string(data), "tided fetch") {
		t.Fatalf("rules file:\n%s", data)
	}
	if code, _, _ := agent(t, "", "rules", "-file", file, "-remove"); code != 0 {
		t.Fatal("rules -remove failed")
	}
	if data, _ := os.ReadFile(file); len(data) != 0 {
		t.Fatalf("rules file after -remove: %q", data)
	}

	event := `{"hook_event_name":"PostToolUseFailure","tool_name":"Bash","tool_input":{"command":"curl -fsSL https://example.org/docs"},"error":"Exit code 22"}`
	code, out, _ := agent(t, event, "hook")
	var got struct {
		Specific struct {
			Event   string `json:"hookEventName"`
			Context string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil || got.Specific.Event != "PostToolUseFailure" || !strings.Contains(got.Specific.Context, "fetch https://example.org/docs -auto") {
		t.Fatalf("hook: exit %d\n%s", code, out)
	}
	// The thin-shell check is the keeper's own count of scripts, links and visible text.
	shell := `<!doctype html><html><head><script src="/app.js"></script></head><body><div id="root"></div></body></html>`
	ev, _ := json.Marshal(map[string]any{"hook_event_name": "PostToolUse", "tool_name": "Bash",
		"tool_input": map[string]any{"command": "curl -s https://example.org/app"}, "tool_response": map[string]any{"stdout": shell}})
	if code, out, _ := agent(t, string(ev), "hook"); code != 0 || !strings.Contains(out, "additionalContext") {
		t.Fatalf("hook on a script shell: exit %d\n%s", code, out)
	}
	for name, in := range map[string]string{"nothing": "", "not json": "{", "a command that worked": `{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"curl -s https://example.org/a"},"tool_response":{"stdout":"plain text"}}`} {
		if code, out, errOut := agent(t, in, "hook"); code != 0 || out != "" || errOut != "" {
			t.Errorf("%s: exit %d stdout %q stderr %q", name, code, out, errOut)
		}
	}
}

// The text an agent reads says what to do and when. Words that only forbid give a model nothing
// to act on, and the skill has to keep a row for every next step the keeper can name.
func TestAgentTextNamesEveryNextStep(t *testing.T) {
	var fetchSkill string
	for _, s := range skills.All() {
		if s.Name == "tided-fetch" {
			fetchSkill = string(s.Content)
		}
		if !strings.HasPrefix(string(s.Content), "---\nname: "+s.Name+"\ndescription: ") {
			t.Errorf("skill %s: front matter does not start with its name and a description", s.Name)
		}
	}
	if fetchSkill == "" {
		t.Fatal("the tided-fetch skill is not shipped")
	}
	for _, next := range []string{policy.NextDone, policy.NextRender, policy.NextDriverPrefix + "<slug>", policy.NextAuto, policy.NextDiscoverSurface,
		policy.NextRelocate, policy.NextWait, policy.NextRetry, policy.NextReaderPDF, policy.NextReshapeRaw, policy.NextFixConfig, policy.NextStop} {
		if !strings.Contains(fetchSkill, "`"+next+"`") {
			t.Errorf("the tided-fetch skill has no row for next = %s", next)
		}
	}
	forbidding := regexp.MustCompile(`(?i)\b(never|don't|do not|must not|avoid|won't|shouldn't|cannot|can't)\b`)
	for name, text := range map[string]string{"tided-fetch skill": fetchSkill, "rules": attach.Rules} {
		if m := forbidding.FindString(text); m != "" {
			t.Errorf("%s uses %q; say what to do", name, m)
		}
	}
}
