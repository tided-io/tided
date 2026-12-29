package attach

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func decoded(t *testing.T, doc string) map[string]any {
	t.Helper()
	var tree map[string]any
	if _, err := toml.Decode(doc, &tree); err != nil {
		t.Fatalf("does not parse: %v\n%s", err, doc)
	}
	return tree
}

// withoutTided is the decoded file with TIDED's table taken out.
func withoutTided(t *testing.T, doc string) map[string]any {
	t.Helper()
	rest, _, _, _, err := codexTree([]byte(doc))
	if err != nil {
		t.Fatalf("%v\n%s", err, doc)
	}
	return rest
}

var codexArgs = []string{"mcp", "-default-project", "notes"}

const codexTable = "[mcp_servers.tided]\ncommand = \"/opt/tided\"\nargs = [\"mcp\", \"-default-project\", \"notes\"]\n"

func TestCodexTableGoesInAndComesOutAsItWent(t *testing.T) {
	for name, doc := range map[string]string{
		"empty":          "",
		"one key":        "model = \"x\"\n",
		"other servers":  "model = \"x\"\n\n[mcp_servers.other]\ncommand = \"o\"\nenv = { TOKEN = \"s3cret-value\" }\n",
		"CR LF":          "model = \"x\"\r\n\r\n[a]\r\nb = 1\r\n",
		"empty servers":  "[mcp_servers]\n",
		"array of table": "[[profile]]\nname = \"a\"\n\n[[profile]]\nname = \"b\"\n",
	} {
		out, changed, err := setCodexServer([]byte(doc), "/opt/tided", codexArgs)
		if err != nil || !changed || !strings.HasPrefix(string(out), doc) {
			t.Errorf("%s: changed=%v err=%v\n%q", name, changed, err, out)
			continue
		}
		if strings.Contains(Diff([]byte(doc), out), "s3cret") {
			t.Errorf("%s: the diff shows a neighbour's value", name)
		}
		if again, changed, err := setCodexServer(out, "/opt/tided", codexArgs); err != nil || changed || string(again) != string(out) {
			t.Errorf("%s: second run changed=%v err=%v", name, changed, err)
		}
		back, changed, err := deleteCodexServer(out)
		if err != nil || !changed || string(back) != doc {
			t.Errorf("%s: delete changed=%v err=%v\nwant %q\n got %q", name, changed, err, doc, back)
		}
		if back, changed, err := deleteCodexServer([]byte(doc)); err != nil || changed || string(back) != doc {
			t.Errorf("%s: delete with nothing to delete changed=%v err=%v", name, changed, err)
		}
	}
	// A file with no final line end gets the one the table needs, and keeps it.
	out, _, err := setCodexServer([]byte("model = \"x\""), "/opt/tided", codexArgs)
	if err != nil || string(out) != "model = \"x\"\n\n"+codexTable {
		t.Fatalf("no final line end: %v\n%q", err, out)
	}
	if back, _, _ := deleteCodexServer(out); string(back) != "model = \"x\"\n" {
		t.Errorf("no final line end, deleted: %q", back)
	}
}

// Codex's own `codex mcp add` rewrites config.toml and puts a new server's tables after the last
// table of the file, which is TIDED's when TIDED was installed last. Those tables are the other
// server's: a second install and an uninstall leave them, and no output repeats their values.
func TestCodexTablesAddedLaterAreKept(t *testing.T) {
	later := "\n[mcp_servers.github]\ncommand = \"gh\"\n\n[mcp_servers.github.env]\nTOKEN = \"s3cret\"\n"
	doc := "model = \"x\"\n\n" + codexTable + later
	if out, changed, err := setCodexServer([]byte(doc), "/opt/tided", codexArgs); err != nil || changed || string(out) != doc {
		t.Fatalf("same install again: changed=%v err=%v\n%s", changed, err, out)
	}
	out, changed, err := setCodexServer([]byte(doc), "/new/tided", []string{"mcp"})
	want := "model = \"x\"\n\n[mcp_servers.tided]\ncommand = \"/new/tided\"\nargs = [\"mcp\"]\n" + later
	if err != nil || !changed || string(out) != want {
		t.Fatalf("install with another command: changed=%v err=%v\n%s", changed, err, out)
	}
	if d := Diff([]byte(doc), out); strings.Contains(d, "s3cret") || strings.Contains(d, "github") {
		t.Errorf("the diff shows the other server:\n%s", d)
	}
	back, changed, err := deleteCodexServer([]byte(doc))
	if err != nil || !changed || string(back) != "model = \"x\"\n"+later {
		t.Fatalf("uninstall: changed=%v err=%v\n%q", changed, err, back)
	}
	if d := Diff([]byte(doc), back); strings.Contains(d, "s3cret") || strings.Contains(d, "github") {
		t.Errorf("the diff of the uninstall shows the other server:\n%s", d)
	}
	// The same when TIDED's table opened the file: no blank line is left leading.
	back, _, err = deleteCodexServer([]byte(codexTable + later))
	if err != nil || string(back) != strings.TrimPrefix(later, "\n") {
		t.Fatalf("uninstall of the first table: %v\n%q", err, back)
	}
}

func TestCodexTableIsFoundWhereverItSits(t *testing.T) {
	// Between two other tables, with a comment that belongs to the one below it.
	doc := "[mcp_servers.a]\ncommand = \"a\"\n\n[mcp_servers.tided]\ncommand = \"old\"\nargs = []\n\n# the last one\n[mcp_servers.z]\ncommand = \"z\"\n"
	out, changed, err := setCodexServer([]byte(doc), "/opt/tided", codexArgs)
	want := "[mcp_servers.a]\ncommand = \"a\"\n\n" + codexTable + "\n# the last one\n[mcp_servers.z]\ncommand = \"z\"\n"
	if err != nil || !changed || string(out) != want {
		t.Fatalf("replace in the middle: changed=%v err=%v\n%s", changed, err, out)
	}
	back, _, err := deleteCodexServer(out)
	if err != nil || string(back) != "[mcp_servers.a]\ncommand = \"a\"\n\n# the last one\n[mcp_servers.z]\ncommand = \"z\"\n" {
		t.Fatalf("delete in the middle: %v\n%q", err, back)
	}

	// A table the user or Codex wrote under TIDED's name is TIDED's entry: its keys, a table
	// under it and a multi-line value go with it, and the neighbours decode as before.
	doc = "top = 1\n\n[mcp_servers.tided]\ncommand = \"mine\"\nargs = [\n  \"mcp\",\n]\nstartup_timeout_sec = 20\n\n[mcp_servers.tided.env]\nTIDED_HOME = \"/x\"\n\n[other]\nk = \"v\"\n"
	out, changed, err = setCodexServer([]byte(doc), "/opt/tided", codexArgs)
	if err != nil || !changed || string(out) != "top = 1\n\n"+codexTable+"\n[other]\nk = \"v\"\n" {
		t.Fatalf("replace a hand-written table: changed=%v err=%v\n%s", changed, err, out)
	}
	back, _, err = deleteCodexServer([]byte(doc))
	if err != nil || string(back) != "top = 1\n\n[other]\nk = \"v\"\n" {
		t.Fatalf("delete a hand-written table: %v\n%q", err, back)
	}

	// A table that already says what the installer would write stays as it is written.
	same := "[mcp_servers.tided]\nargs = [ 'mcp', '-default-project', 'notes' ]   # ours\ncommand = '/opt/tided'\n"
	if out, changed, err := setCodexServer([]byte(same), "/opt/tided", codexArgs); err != nil || changed || string(out) != same {
		t.Errorf("an equal table: changed=%v err=%v\n%s", changed, err, out)
	}

	// A header with spaces and a quoted key is the same table.
	spelled := "[ mcp_servers . \"tided\" ] # here\ncommand = \"old\"\n\n[z]\nk = 1\n"
	if out, changed, err := setCodexServer([]byte(spelled), "/opt/tided", codexArgs); err != nil || !changed || string(out) != codexTable+"\n[z]\nk = 1\n" {
		t.Errorf("a header spelled another way: changed=%v err=%v\n%s", changed, err, out)
	}
}

// What a person lets Codex do with TIDED's tools is in TIDED's own table: whether the server is
// started, which tools the model gets, and which run without asking. An install that leaves the
// registration as it is leaves the file; one that changes it keeps these limits, however they are
// written, and drops every other key as before.
func TestCodexInstallKeepsThePersonsLimits(t *testing.T) {
	const answers = "default_tools_approval_mode = \"approve\" # mine\n"
	const perTool = "\n[mcp_servers.tided.tools.tided_fetch]\napproval_mode = \"approve\"\n\n[mcp_servers.tided.tools.tided_read]\napproval_mode = \"prompt\"\n"
	const tail = "\n[z]\nk = 1\n"
	same := codexTable + answers + perTool + tail
	if out, changed, err := setCodexServer([]byte(same), "/opt/tided", codexArgs); err != nil || changed || string(out) != same {
		t.Fatalf("the same registration: changed=%v err=%v\n%s", changed, err, out)
	}
	for name, c := range map[string]struct{ doc, want string }{
		"the same registration with a key that is not kept": {
			codexTable + "startup_timeout_sec = 20\n" + answers + tail,
			codexTable + answers + tail,
		},
		"a key and tables": {
			"[mcp_servers.tided]\n" + answers + "command = \"old\"\nstartup_timeout_sec = 20\n" + perTool + tail,
			codexTable + answers + perTool + tail,
		},
		"switched off": {
			"[mcp_servers.tided]\ncommand = \"old\"\nenabled = false # for now\n" + tail,
			codexTable + "enabled = false # for now\n" + tail,
		},
		"some of the tools, over several lines": {
			"[mcp_servers.tided]\nenabled_tools = [\n  \"tided_list\",\n  \"tided_read\",\n]\ncommand = \"old\"\nargs = [\n  \"mcp\",\n]\ndisabled_tools = [\"tided_fetch\"]\n" + tail,
			codexTable + "enabled_tools = [\n\"tided_list\",\n\"tided_read\",\n]\ndisabled_tools = [\"tided_fetch\"]\n" + tail,
		},
		"a line in a string is not a limit": {
			"[mcp_servers.tided]\ncommand = \"old\"\ncwd = \"\"\"\nenabled = false\n\"\"\"\n" + tail,
			codexTable + tail,
		},
		"a server elsewhere is not a limit": {
			"[mcp_servers.tided]\nurl = \"https://example.org/mcp\"\nbearer_token_env_var = \"T\"\nenabled = true\n" + tail,
			codexTable + "enabled = true\n" + tail,
		},
		"between other tables": {
			"[mcp_servers.tided]\ncommand = \"old\"\n\n[mcp_servers.tided.env]\ntools = \"1\"\n\n[mcp_servers.tided.tools.tided_fetch]\napproval_mode = \"approve\"\n\n\n[mcp_servers.tided.http_headers]\nB = \"2\"\n" + tail,
			codexTable + "\n[mcp_servers.tided.tools.tided_fetch]\napproval_mode = \"approve\"\n" + tail,
		},
		"dotted, at the end of the file": {
			"[mcp_servers.tided]\ncommand = \"old\"\ntools.tided_fetch.approval_mode = \"approve\"",
			codexTable + "tools.tided_fetch.approval_mode = \"approve\"\n",
		},
		"inline, with CR LF": {
			"a = 1\r\n\r\n[mcp_servers.tided]\r\ncommand = \"old\"\r\ntools = { tided_fetch = { approval_mode = \"approve\" } }\r\n",
			"a = 1\r\n\r\n" + strings.ReplaceAll(codexTable, "\n", "\r\n") + "tools = { tided_fetch = { approval_mode = \"approve\" } }\r\n",
		},
	} {
		out, changed, err := setCodexServer([]byte(c.doc), "/opt/tided", codexArgs)
		if err != nil || !changed || string(out) != c.want {
			t.Errorf("%s: changed=%v err=%v\nwant %q\n got %q", name, changed, err, c.want, out)
		}
	}
	// A setting the installer cannot carry over is not dropped without a word.
	spread := "[mcp_servers.tided]\ncommand = \"old\"\nenabled_tools = [\"\"\"\n  tided_read\"\"\"]\n"
	if out, changed, err := setCodexServer([]byte(spread), "/opt/tided", codexArgs); !errors.Is(err, errLeftAlone) || changed {
		t.Errorf("a setting over two lines: changed=%v err=%v\n%s", changed, err, out)
	}
	// Uninstall takes the whole table, the answers included.
	if back, _, err := deleteCodexServer([]byte("a = 1\n\n" + same)); err != nil || string(back) != "a = 1\n"+tail {
		t.Errorf("uninstall: %v\n%q", err, back)
	}
}

func TestCodexFilesTheInstallerDoesNotEdit(t *testing.T) {
	for name, doc := range map[string]string{
		// TOML closes an inline table: a [mcp_servers.tided] header after it is an error to
		// Codex, though the decoder used here accepts it.
		"inline servers":   "mcp_servers = { github = { command = \"gh\" } }\n",
		"dotted servers":   "mcp_servers.github.command = \"gh\"\n\n[x]\ny = 1\n",
		"dotted entry":     "mcp_servers.tided.command = \"mine\"\n",
		"inline entry":     "[mcp_servers]\ntided = { command = \"mine\" }\n",
		"not TOML":         "model = \n[[[\n",
		"servers a number": "mcp_servers = 3\n",
	} {
		if out, changed, err := setCodexServer([]byte(doc), "/opt/tided", codexArgs); !errors.Is(err, errLeftAlone) || changed {
			t.Errorf("%s: install changed=%v err=%v\n%s", name, changed, err, out)
		}
	}
	for name, doc := range map[string]string{
		"dotted entry": "mcp_servers.tided.command = \"mine\"\n",
		"inline entry": "[mcp_servers]\ntided = { command = \"mine\" }\n",
		"not TOML":     "model = \n[[[\n",
	} {
		if out, changed, err := deleteCodexServer([]byte(doc)); !errors.Is(err, errLeftAlone) || changed {
			t.Errorf("%s: uninstall changed=%v err=%v\n%s", name, changed, err, out)
		}
	}
}

// Whatever the lines look like, an edit is written only when every value outside TIDED's table
// decodes as it did before.
func TestCodexEditKeepsEveryOtherValue(t *testing.T) {
	for name, doc := range map[string]string{
		"a header inside a string below": "[mcp_servers.tided]\ncommand = \"old\"\n\n[notes]\ntext = \"\"\"\n[mcp_servers.fake]\ncommand = \"x\"\n\"\"\"\n",
		"a header inside a string above": "[notes]\ntext = '''\n[mcp_servers.other]\n'''\n\n[mcp_servers.tided]\ncommand = \"old\"\n",
		"keys after the table":           "[mcp_servers.github]\ncommand = \"gh\"\n\n[mcp_servers.tided]\ncommand = \"old\"\n# a note\nenabled = false\n",
		"an array of tables under it":    "[mcp_servers.tided]\ncommand = \"old\"\n\n[[mcp_servers.tided.rule]]\nn = 1\n\n[[mcp_servers.tided.rule]]\nn = 2\n\n[tail]\nz = [1, 2]\n",
		"mixed line ends":                "a = 1\r\n\n[mcp_servers.tided]\r\ncommand = \"old\"\n\r\n[tail]\r\nz = 2\n",
	} {
		rest := withoutTided(t, doc)
		out, changed, err := setCodexServer([]byte(doc), "/opt/tided", codexArgs)
		switch {
		case errors.Is(err, errLeftAlone):
		case err != nil || !changed:
			t.Errorf("%s: install changed=%v err=%v", name, changed, err)
		default:
			if !reflect.DeepEqual(withoutTided(t, string(out)), rest) {
				t.Errorf("%s: install changed another value\n%s", name, out)
			}
			if got := decoded(t, string(out))["mcp_servers"].(map[string]any)["tided"]; !isCodexEntry(got, "/opt/tided", codexArgs) {
				t.Errorf("%s: the entry reads %v", name, got)
			}
		}
		back, changed, err := deleteCodexServer([]byte(doc))
		switch {
		case errors.Is(err, errLeftAlone):
		case err != nil || !changed:
			t.Errorf("%s: uninstall changed=%v err=%v", name, changed, err)
		default:
			if !reflect.DeepEqual(decoded(t, string(back)), rest) && !(len(rest) == 0 && len(decoded(t, string(back))) == 0) {
				t.Errorf("%s: uninstall changed another value\n%s", name, back)
			}
			if strings.Contains(string(back), "old") {
				t.Errorf("%s: uninstall left part of the entry\n%s", name, back)
			}
		}
	}
	// A key written after TIDED's table and before the next header is a key of TIDED's table,
	// by TOML's own rule, and goes with it. The server above keeps its values.
	doc := "[mcp_servers.github]\ncommand = \"gh\"\n\n[mcp_servers.tided]\ncommand = \"t\"\nenabled = false\n"
	back, _, err := deleteCodexServer([]byte(doc))
	if err != nil || string(back) != "[mcp_servers.github]\ncommand = \"gh\"\n" {
		t.Errorf("a key after the table: %v\n%q", err, back)
	}
}
