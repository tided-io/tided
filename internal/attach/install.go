package attach

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/BurntSushi/toml"
)

// Harnesses are the agent harnesses the installer knows, in the order `all` runs them.
var Harnesses = []string{"claude", "codex", "antigravity"}

// ServerName is the name TIDED's MCP server is registered under.
const ServerName = "tided"

// SkillFile is one skill to install: its directory name and its SKILL.md.
type SkillFile struct {
	Name    string
	Content []byte
}

// ClaudeCLI runs Claude Code's own command. Claude Code keeps user-level servers in a state
// file it rewrites while running, so that one registration goes through `claude mcp`.
type ClaudeCLI interface {
	Available() bool
	Run(args ...string) (output string, err error)
}

// Options say where and what to install.
type Options struct {
	Scope  string // "user" or "project"
	Dir    string // the project directory, for project scope
	Home   string // the user's home directory
	Getenv func(string) string
	Bin    string      // the command a harness runs
	Args   []string    // its arguments, starting with "mcp"
	Skills []SkillFile // skills to write; none when empty
	Hook   bool        // add the Claude Code hook
	DryRun bool
	Out    io.Writer
	Claude ClaudeCLI
}

// Report counts what a run did. A run with LeftAlone or Failed above zero did not do all it
// was asked.
type Report struct {
	Changed, Unchanged, LeftAlone, Failed int
}

// Add sums two reports.
func (r Report) Add(o Report) Report {
	return Report{r.Changed + o.Changed, r.Unchanged + o.Unchanged, r.LeftAlone + o.LeftAlone, r.Failed + o.Failed}
}

// layout is where one harness keeps what the installer writes, for one scope.
type layout struct {
	mode      fs.FileMode // of a registration file the installer creates
	title     string
	mcpJSON   string // a JSON file with an mcpServers object
	mcpTOML   string // Codex's config.toml
	claudeCLI bool   // registration goes through `claude mcp`
	state     string // the file Claude Code keeps user-level servers in; read only
	skills    string // the directory skills go in
	sameAs    string // a second directory the harness also reads skills from
	settings  string // Claude Code's settings.json, for the hook
}

// layoutFor is the layout with the mode a new registration file gets: a project file is one to
// check in, and a user file can come to hold another server's token.
func layoutFor(harness string, o Options) (layout, error) {
	l, err := layoutOf(harness, o)
	l.mode = 0o600
	if o.Scope == "project" {
		l.mode = 0o644
	}
	return l, err
}

func layoutOf(harness string, o Options) (layout, error) {
	env := o.Getenv
	if env == nil {
		env = func(string) string { return "" }
	}
	project := o.Scope == "project"
	if !project && o.Scope != "user" {
		return layout{}, fmt.Errorf("scope %q: want user or project", o.Scope)
	}
	if project && o.Dir == "" {
		return layout{}, errors.New("project scope needs a directory")
	}
	if !project && o.Home == "" {
		return layout{}, errors.New("user scope needs a home directory")
	}
	switch harness {
	case "claude":
		if project {
			return layout{
				title:    "Claude Code (project)",
				mcpJSON:  filepath.Join(o.Dir, ".mcp.json"),
				skills:   filepath.Join(o.Dir, ".claude", "skills"),
				settings: filepath.Join(o.Dir, ".claude", "settings.json"),
			}, nil
		}
		dir, state := filepath.Join(o.Home, ".claude"), filepath.Join(o.Home, ".claude.json")
		if custom := env("CLAUDE_CONFIG_DIR"); custom != "" {
			dir, state = custom, filepath.Join(custom, ".claude.json")
		}
		return layout{
			title: "Claude Code (user)", claudeCLI: true, state: state,
			skills: filepath.Join(dir, "skills"), settings: filepath.Join(dir, "settings.json"),
		}, nil
	case "codex":
		if project {
			return layout{}, errors.New("Codex reads one user-level file; run with -scope user")
		}
		dir := filepath.Join(o.Home, ".codex")
		if custom := env("CODEX_HOME"); custom != "" {
			dir = custom
		}
		return layout{title: "Codex (user)", mcpTOML: filepath.Join(dir, "config.toml"), skills: filepath.Join(dir, "skills")}, nil
	case "antigravity":
		if project {
			return layout{
				title:   "Antigravity (project)",
				mcpJSON: filepath.Join(o.Dir, ".agents", "mcp_config.json"),
				skills:  filepath.Join(o.Dir, ".agents", "skills"),
			}, nil
		}
		return layout{
			title:   "Antigravity (user)",
			mcpJSON: filepath.Join(o.Home, ".gemini", "config", "mcp_config.json"),
			skills:  filepath.Join(o.Home, ".gemini", "config", "skills"),
			sameAs:  filepath.Join(o.Home, ".agents", "skills"),
		}, nil
	}
	return layout{}, fmt.Errorf("harness %q: want claude, codex or antigravity", harness)
}

type runner struct {
	o   Options
	rep Report
}

func (r *runner) say(format string, a ...any) { fmt.Fprintf(r.o.Out, format+"\n", a...) }

func (r *runner) unchanged(what string) {
	r.rep.Unchanged++
	r.say("  %s: unchanged", what)
}

func (r *runner) leftAlone(what string, err error) {
	r.rep.LeftAlone++
	r.say("  %s: %s", what, err)
}

func (r *runner) failed(what string, err error) {
	r.rep.Failed++
	r.say("  %s: failed: %s", what, err)
}

func (r *runner) problem(what string, err error) {
	if errors.Is(err, errLeftAlone) {
		r.leftAlone(what, err)
		return
	}
	r.failed(what, err)
}

// oneStep adapts an edit made in one place to the form editFile takes.
func oneStep(out []byte, changed bool, err error) ([]byte, [][]byte, error) {
	if err != nil || !changed {
		return out, nil, err
	}
	return out, [][]byte{out}, nil
}

// editFile applies edit to the file at path under the rules for every write: the diff is
// printed first, a backup is kept, a link is followed and a dry run writes nothing.
func (r *runner) editFile(what, path string, newMode fs.FileMode, whole bool, edit func(was []byte) ([]byte, [][]byte, error)) {
	target, was, exists, mode, err := readTarget(path)
	if err != nil {
		r.problem(what, err)
		return
	}
	out, steps, err := edit(was)
	if err != nil {
		r.problem(what+" "+path, err)
		return
	}
	if len(steps) == 0 || bytes.Equal(out, was) {
		r.unchanged(what + " " + path)
		return
	}
	r.say("  %s: %s", what, path)
	if whole && !exists {
		r.say("    new file, %d lines", bytes.Count(out, []byte("\n")))
	} else {
		for _, line := range strings.Split(strings.TrimRight(Diff(append([][]byte{was}, steps...)...), "\n"), "\n") {
			r.say("    %s", line)
		}
	}
	if r.o.DryRun {
		r.rep.Changed++
		r.say("    dry run: nothing written")
		return
	}
	backup, err := writeTarget(target, was, out, exists, mode, newMode)
	if err != nil {
		r.problem(what+" "+path, err)
		return
	}
	r.rep.Changed++
	if backup != "" {
		r.say("    written; the file as it was is kept at %s", backup)
	} else {
		r.say("    written")
	}
}

// serverEntry is the registration written into a JSON file.
type serverEntry struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

func (r *runner) entry() serverEntry {
	return serverEntry{Command: r.o.Bin, Args: append([]string{}, r.o.Args...)}
}

// Install registers TIDED with one harness.
func Install(harness string, o Options) Report {
	r := &runner{o: o}
	l, err := layoutFor(harness, o)
	if err != nil {
		r.say("%s:", harness)
		r.leftAlone("not installed", err)
		return r.rep
	}
	r.say("%s:", l.title)
	path := []string{"mcpServers", ServerName}
	switch {
	case l.claudeCLI:
		r.claudeUser(l, false)
	case l.mcpJSON != "":
		r.editFile("registration", l.mcpJSON, l.mode, false, func(was []byte) ([]byte, [][]byte, error) {
			return oneStep(SetMember(was, path, r.entry()))
		})
	case l.mcpTOML != "":
		r.editFile("registration", l.mcpTOML, 0o600, false, func(was []byte) ([]byte, [][]byte, error) {
			return oneStep(setCodexServer(was, r.o.Bin, r.o.Args))
		})
	}
	for _, s := range o.Skills {
		r.installSkill(l, s)
	}
	if o.Hook {
		if l.settings == "" {
			r.say("  hook: Claude Code only; nothing to add here")
		} else if !isTidedHook(joinCommand([]string{r.o.Bin, "agent", "hook"})) {
			// Uninstall knows TIDED's handlers by their program name, so only such a one is added.
			r.leftAlone("hook", leftAlone("the hook is known by its program name: -bin has to name a file called tided"))
		} else {
			r.editFile("hook", l.settings, 0o644, false, func(was []byte) ([]byte, [][]byte, error) {
				return SetHooks(was, HookEvents, r.o.Bin)
			})
		}
	}
	return r.rep
}

// Uninstall removes what Install wrote for one harness: the registration, the hook handlers
// that run `tided agent hook`, and each skill file that still holds the bytes TIDED ships.
func Uninstall(harness string, o Options) Report {
	r := &runner{o: o}
	l, err := layoutFor(harness, o)
	if err != nil {
		r.say("%s:", harness)
		r.leftAlone("not uninstalled", err)
		return r.rep
	}
	r.say("%s:", l.title)
	path := []string{"mcpServers", ServerName}
	switch {
	case l.claudeCLI:
		r.claudeUser(l, true)
	case l.mcpJSON != "":
		r.editFile("registration", l.mcpJSON, l.mode, false, func(was []byte) ([]byte, [][]byte, error) {
			return oneStep(DeleteMember(was, path))
		})
	case l.mcpTOML != "":
		r.editFile("registration", l.mcpTOML, 0o600, false, func(was []byte) ([]byte, [][]byte, error) {
			return oneStep(deleteCodexServer(was))
		})
	}
	for _, s := range o.Skills {
		r.uninstallSkill(l, s)
	}
	if l.settings != "" {
		r.editFile("hook", l.settings, 0o644, false, func(was []byte) ([]byte, [][]byte, error) {
			return DeleteHooks(was, HookEvents)
		})
	}
	return r.rep
}

// claudeState reads TIDED's user-level registration from Claude Code's state file.
func claudeState(path string) (entry serverEntry, present bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return serverEntry{}, false
	}
	var state struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	if json.Unmarshal(data, &state) != nil {
		return serverEntry{}, false
	}
	raw, ok := state.Servers[ServerName]
	if !ok {
		return serverEntry{}, false
	}
	_ = json.Unmarshal(raw, &entry)
	return entry, true
}

func (r *runner) claudeUser(l layout, remove bool) {
	have, present := claudeState(l.state)
	want := r.entry()
	switch {
	case remove && !present:
		r.unchanged("registration")
		return
	case !remove && present && have.Command == want.Command && reflect.DeepEqual(append([]string{}, have.Args...), want.Args):
		r.unchanged("registration")
		return
	}
	var commands [][]string
	if present {
		commands = append(commands, []string{"mcp", "remove", "--scope", "user", ServerName})
	}
	if !remove {
		commands = append(commands, append([]string{"mcp", "add", "--scope", "user", ServerName, "--", want.Command}, want.Args...))
	}
	r.say("  registration: through Claude Code's own command")
	for _, c := range commands {
		r.say("    claude %s", joinCommand(c))
	}
	if r.o.DryRun {
		r.rep.Changed++
		r.say("    dry run: nothing run")
		return
	}
	if r.o.Claude == nil || !r.o.Claude.Available() {
		r.rep.LeftAlone++
		r.say("    the claude command is not on PATH, so nothing was run; run the lines above once it is")
		return
	}
	for _, c := range commands {
		if out, err := r.o.Claude.Run(c...); err != nil {
			r.rep.Failed++
			r.say("    failed: %s %s", err, strings.TrimSpace(out))
			return
		}
	}
	r.rep.Changed++
	r.say("    done")
}

func (r *runner) installSkill(l layout, s SkillFile) {
	what := "skill " + s.Name
	dir := filepath.Join(l.skills, s.Name)
	if l.sameAs != "" {
		if _, err := os.Lstat(filepath.Join(l.sameAs, s.Name)); err == nil {
			r.rep.Unchanged++
			r.say("  %s: already at %s, which this harness also reads", what, filepath.Join(l.sameAs, s.Name))
			return
		}
	}
	if info, err := os.Lstat(dir); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		r.leftAlone(what, leftAlone("%s is a link to a skill kept elsewhere", dir))
		return
	}
	r.editFile(what, filepath.Join(dir, "SKILL.md"), 0o644, true, func(was []byte) ([]byte, [][]byte, error) {
		return oneStep(s.Content, !bytes.Equal(was, s.Content), nil)
	})
}

func (r *runner) uninstallSkill(l layout, s SkillFile) {
	what := "skill " + s.Name
	dir := filepath.Join(l.skills, s.Name)
	file := filepath.Join(dir, "SKILL.md")
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		r.unchanged(what)
		return
	}
	if err == nil && info.Mode()&fs.ModeSymlink != 0 {
		r.unchanged(what + " (a link to a skill kept elsewhere)")
		return
	}
	data, err := os.ReadFile(file)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		r.unchanged(what)
	case err != nil:
		r.failed(what, err)
	case !bytes.Equal(data, s.Content):
		r.leftAlone(what, leftAlone("%s differs from the file TIDED ships, so it stays", file))
	case r.o.DryRun:
		r.rep.Changed++
		r.say("  %s: would remove %s", what, file)
	default:
		if err := os.Remove(file); err != nil {
			r.failed(what, err)
			return
		}
		_ = os.Remove(dir) // goes when the skill file was all it held
		r.rep.Changed++
		r.say("  %s: removed %s", what, file)
	}
}

// tomlString writes s as a TOML basic string.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		switch {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteRune(c)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, c)
		default:
			b.WriteRune(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

type codexConfig struct {
	Servers map[string]struct {
		Command string   `toml:"command"`
		Args    []string `toml:"args"`
	} `toml:"mcp_servers"`
}

// codexOutside decodes the file without TIDED's block and refuses one that does not parse or
// that holds a table of TIDED's name of its own.
func codexOutside(was []byte) (tree map[string]any, err error) {
	rest, _, err := DeleteBlock(was, TOMLMarkers)
	if err != nil {
		return nil, err
	}
	if _, err := toml.Decode(string(rest), &tree); err != nil {
		return nil, leftAlone("the file does not parse as TOML")
	}
	switch servers := tree["mcp_servers"].(type) {
	case nil:
	case map[string]any:
		if _, taken := servers[ServerName]; taken {
			return nil, leftAlone("the file has a [mcp_servers.%s] table outside TIDED's markers", ServerName)
		}
	default:
		return nil, leftAlone("mcp_servers is not a table")
	}
	return tree, nil
}

func setCodexServer(was []byte, bin string, args []string) ([]byte, bool, error) {
	outside, err := codexOutside(was)
	if err != nil {
		return nil, false, err
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = tomlString(a)
	}
	block := "[mcp_servers." + ServerName + "]\ncommand = " + tomlString(bin) + "\nargs = [" + strings.Join(quoted, ", ") + "]"
	out, changed, err := SetBlock(was, TOMLMarkers, block)
	if err != nil || !changed {
		return out, false, err
	}
	// The result has to read back as the entry asked for, with the rest of the file as it was.
	var got codexConfig
	if _, err := toml.Decode(string(out), &got); err != nil {
		return nil, false, leftAlone("the edit would not leave a file that parses as TOML")
	}
	entry, ok := got.Servers[ServerName]
	if !ok || entry.Command != bin || !reflect.DeepEqual(append([]string{}, entry.Args...), append([]string{}, args...)) {
		return nil, false, leftAlone("the edit would not leave the entry as written")
	}
	after, err := codexOutside(out)
	if err != nil || !reflect.DeepEqual(after, outside) {
		return nil, false, leftAlone("the edit would change another entry")
	}
	return out, true, nil
}

func deleteCodexServer(was []byte) ([]byte, bool, error) {
	out, changed, err := DeleteBlock(was, TOMLMarkers)
	if err != nil || !changed {
		return was, false, err
	}
	var tree map[string]any
	if _, err := toml.Decode(string(out), &tree); err != nil {
		return nil, false, leftAlone("the edit would not leave a file that parses as TOML")
	}
	return out, true, nil
}

// Status prints, for one harness, whether the registration, the skills and the hook are present.
func Status(harness string, o Options) {
	l, err := layoutFor(harness, o)
	if err != nil {
		return // a scope the harness does not have
	}
	fmt.Fprintf(o.Out, "%s:\n", l.title)
	entry, present := serverEntry{}, false
	switch {
	case l.claudeCLI:
		entry, present = claudeState(l.state)
	case l.mcpJSON != "":
		if data, err := os.ReadFile(l.mcpJSON); err == nil {
			var doc struct {
				Servers map[string]serverEntry `json:"mcpServers"`
			}
			if json.Unmarshal(data, &doc) == nil {
				entry, present = doc.Servers[ServerName]
			}
		}
	case l.mcpTOML != "":
		if data, err := os.ReadFile(l.mcpTOML); err == nil {
			var doc codexConfig
			if _, err := toml.Decode(string(data), &doc); err == nil {
				if e, ok := doc.Servers[ServerName]; ok {
					entry, present = serverEntry{Command: e.Command, Args: e.Args}, true
				}
			}
		}
	}
	if present {
		fmt.Fprintf(o.Out, "  registration: present (%s)\n", joinCommand(append([]string{entry.Command}, entry.Args...)))
	} else {
		fmt.Fprintf(o.Out, "  registration: absent\n")
	}
	for _, s := range o.Skills {
		state := "absent"
		for _, dir := range []string{l.skills, l.sameAs} {
			if dir == "" {
				continue
			}
			if data, err := os.ReadFile(filepath.Join(dir, s.Name, "SKILL.md")); err == nil {
				state = "present"
				if !bytes.Equal(data, s.Content) {
					state = "present, differs from the file TIDED ships"
				}
				break
			}
		}
		fmt.Fprintf(o.Out, "  skill %s: %s\n", s.Name, state)
	}
	if l.settings != "" {
		state := "absent"
		if data, err := os.ReadFile(l.settings); err == nil && HasHooks(data, HookEvents) {
			state = "present"
		}
		fmt.Fprintf(o.Out, "  hook: %s\n", state)
	}
}

// EditRules writes, or with remove takes out, the rules block of an instruction file.
func EditRules(path string, remove bool, o Options) Report {
	r := &runner{o: o}
	r.say("rules:")
	r.editFile("rules", path, 0o644, false, func(was []byte) ([]byte, [][]byte, error) {
		if remove {
			return oneStep(DeleteBlock(was, MarkdownMarkers))
		}
		return oneStep(SetBlock(was, MarkdownMarkers, Rules))
	})
	return r.rep
}
