package attach

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSplitCommandReadsOneSimpleCommand(t *testing.T) {
	for line, want := range map[string][]string{
		`curl https://example.org/a`:             {"curl", "https://example.org/a"},
		`curl -s  'https://example.org/a b'`:     {"curl", "-s", "https://example.org/a b"},
		`curl "https://example.org/?q=1&r=2"`:    {"curl", "https://example.org/?q=1&r=2"},
		`curl -H "Accept: text/html" http://h/x`: {"curl", "-H", "Accept: text/html", "http://h/x"},
		`/usr/bin/curl https://h/a\ b`:           {"/usr/bin/curl", "https://h/a b"},
		`'/opt/my tools/tided' agent hook`:       {"/opt/my tools/tided", "agent", "hook"},
		`curl "a\"b"`:                            {"curl", `a"b`},
	} {
		got, simple := splitCommand(line)
		if !simple || strings.Join(got, "\x00") != strings.Join(want, "\x00") {
			t.Errorf("%q: got %q simple=%v, want %q", line, got, simple, want)
		}
		if back, ok := splitCommand(joinCommand(got)); !ok || strings.Join(back, "\x00") != strings.Join(got, "\x00") {
			t.Errorf("%q: quoting does not round-trip: %q", line, joinCommand(got))
		}
	}
	for _, line := range []string{
		``, `   `, `curl https://h/a | head`, `curl https://h/a && echo ok`, `curl https://h/a; rm x`,
		`curl https://h/a > out`, `curl $URL`, "curl `cat u`", `curl "$(cat u)"`, `curl 'unterminated`,
		`curl "unterminated`, "curl https://h/a\nrm x", `curl https://h/*`, `curl ~/x`, `curl https://h/a &`,
		`cd /tmp && curl https://h/a`, `curl https://h/a #x`, `curl https://h/{a,b}`, `curl \`,
	} {
		if words, simple := splitCommand(line); simple {
			t.Errorf("%q read as the simple command %q", line, words)
		}
	}
}

// hashMarkers are a second marker style, for a file whose comments start with a hash.
var hashMarkers = Markers{Begin: "# tided:begin", End: "# tided:end"}

func TestMarkerBlockIsTheOnlyPartThatChanges(t *testing.T) {
	body := "[mcp_servers.tided]\ncommand = \"tided\"\nargs = [\"mcp\"]"
	for name, doc := range map[string]string{
		"empty":            "",
		"ends with a line": "model = \"x\"\n\n[mcp_servers.other]\ncommand = \"o\"\n",
		"no final line":    "model = \"x\"",
		"CR LF":            "model = \"x\"\r\n[a]\r\nb = 1\r\n",
	} {
		out, changed, err := SetBlock([]byte(doc), hashMarkers, body)
		if err != nil || !changed || !strings.HasPrefix(string(out), doc) {
			t.Errorf("%s: changed=%v err=%v\n%q", name, changed, err, out)
			continue
		}
		if again, changed, err := SetBlock(out, hashMarkers, body); err != nil || changed || string(again) != string(out) {
			t.Errorf("%s: second run changed=%v err=%v", name, changed, err)
		}
		newer, changed, err := SetBlock(out, hashMarkers, strings.Replace(body, `"tided"`, `"/opt/tided"`, 1))
		if err != nil || !changed || strings.Count(string(newer), hashMarkers.Begin) != 1 || !strings.Contains(string(newer), "/opt/tided") {
			t.Errorf("%s: replace changed=%v err=%v\n%q", name, changed, err, newer)
		}
		back, changed, err := DeleteBlock(out, hashMarkers)
		want := doc
		if doc != "" && !strings.HasSuffix(doc, "\n") {
			want = doc + "\n" // the one line end the block needed stays
		}
		if err != nil || !changed || string(back) != want {
			t.Errorf("%s: delete changed=%v err=%v\nwant %q\n got %q", name, changed, err, want, back)
		}
	}
	// A block in the middle of a file is replaced where it is, and what follows it stays.
	mid := "a = 1\n# tided:begin\nold = true\n# tided:end\n\n[tail]\nz = 2\n"
	out, _, err := SetBlock([]byte(mid), hashMarkers, body)
	if err != nil || !strings.HasPrefix(string(out), "a = 1\n# tided:begin\n[mcp_servers.tided]") || !strings.HasSuffix(string(out), "# tided:end\n\n[tail]\nz = 2\n") {
		t.Errorf("middle block: %v\n%q", err, out)
	}
	if back, _, err := DeleteBlock([]byte(mid), hashMarkers); err != nil || string(back) != "a = 1\n\n[tail]\nz = 2\n" {
		t.Errorf("middle delete: %v\n%q", err, back)
	}
	for name, doc := range map[string]string{
		"begin with no end": "# tided:begin\nx = 1\n",
		"end with no begin": "x = 1\n# tided:end\n",
		"two blocks":        "# tided:begin\n# tided:end\n# tided:begin\n# tided:end\n",
	} {
		if _, _, err := SetBlock([]byte(doc), hashMarkers, body); !errors.Is(err, errLeftAlone) {
			t.Errorf("%s: set err = %v", name, err)
		}
		if _, _, err := DeleteBlock([]byte(doc), hashMarkers); !errors.Is(err, errLeftAlone) {
			t.Errorf("%s: delete err = %v", name, err)
		}
	}
}

func TestDiffShowsTheEditAndNoNeighbour(t *testing.T) {
	before := "{\n  \"mcpServers\": {\n    \"other\": {\"command\": \"x\", \"env\": {\"TOKEN\": \"s3cret-value\"}}\n  }\n}\n"
	after, _, err := SetMember([]byte(before), serverPath, tidedServer)
	if err != nil {
		t.Fatal(err)
	}
	d := Diff([]byte(before), after)
	want := "@@ line 3\n+     \"tided\": {\n+       \"command\": \"tided\",\n+       \"args\": [\n+         \"mcp\",\n+         \"-default-project\",\n+         \"notes\"\n+       ]\n+     },\n"
	if d != want {
		t.Errorf("diff of an insert:\n%s\nwant:\n%s", d, want)
	}
	back, _, _ := DeleteMember(after, serverPath)
	if d := Diff(after, back); d != strings.ReplaceAll(want, "+ ", "- ") {
		t.Errorf("diff of a delete:\n%s", d)
	}
	// A file on one line: the secret sits on the changed line and still stays out of the diff.
	one := `{"mcpServers":{"other":{"env":{"TOKEN":"s3cret-value"}}},"k":1}`
	after, _, err = SetMember([]byte(one), serverPath, tidedServer)
	if err != nil {
		t.Fatal(err)
	}
	if d := Diff([]byte(one), after); d != "@@ line 1\n+ …\"tided\":{\"command\":\"tided\",\"args\":[\"mcp\",\"-default-project\",\"notes\"]},…\n" {
		t.Errorf("diff of a one-line file:\n%s", d)
	}
	// An entry replaced in place shows the old and the new entry and nothing else.
	old := "{\n  \"mcpServers\": {\n    \"a\": {\"token\": \"s3cret-value\"},\n    \"tided\": {\"command\": \"/old/tided\"},\n    \"z\": {\"token\": \"s3cret-value\"}\n  }\n}\n"
	after, _, err = SetMember([]byte(old), serverPath, tidedServer)
	if err != nil {
		t.Fatal(err)
	}
	d = Diff([]byte(old), after)
	if strings.Contains(d, "s3cret-value") || !strings.HasPrefix(d, "@@ line 4\n- …\"command\": \"/old/tided\"…\n+       \"command\": \"tided\",\n") {
		t.Errorf("diff of a replace:\n%s", d)
	}
	// A block added at the end of a file starts on the line after its last one.
	toml, _, _ := SetBlock([]byte("a = 1\n"), hashMarkers, "b = 2")
	if d := Diff([]byte("a = 1\n"), toml); d != "@@ line 2\n+ \n+ # tided:begin\n+ b = 2\n+ # tided:end\n" {
		t.Errorf("diff of an appended block:\n%q", d)
	}
	if Diff([]byte(one), []byte(one)) != "" || Diff([]byte(one)) != "" {
		t.Error("equal files have a diff")
	}
}

func TestDiffOfSeveralPlacesShowsEachPlaceAlone(t *testing.T) {
	// Another program's hook sits between the two places TIDED edits. On one line it would be
	// inside any single span that covers both edits.
	for name, doc := range map[string]string{
		"one line": `{"hooks":{"PostToolUse":[{"hooks":[{"type":"command","command":"audit --token s3cret-value"}]}],"PostToolUseFailure":[{"hooks":[{"type":"command","command":"/old/tided agent hook"}]}]}}`,
		"lines":    "{\n  \"hooks\": {\n    \"PostToolUse\": [\n      {\"hooks\": [{\"type\": \"command\", \"command\": \"audit --token s3cret-value\"}]}\n    ],\n    \"PostToolUseFailure\": [\n      {\"hooks\": [{\"type\": \"command\", \"command\": \"/old/tided agent hook\"}]}\n    ]\n  }\n}\n",
	} {
		out, steps, err := SetHooks([]byte(doc), HookEvents, "/new/tided")
		if err != nil || len(steps) != 3 {
			t.Fatalf("%s: steps=%d err=%v", name, len(steps), err)
		}
		d := Diff(append([][]byte{[]byte(doc)}, steps...)...)
		if strings.Contains(d, "s3cret-value") || strings.Contains(d, "audit") {
			t.Errorf("%s: the diff shows another program's hook:\n%s", name, d)
		}
		if strings.Count(d, "@@ line") != 3 || strings.Count(d, "/old/tided agent hook") != 1 || strings.Count(d, "/new/tided agent hook") != 4 {
			t.Errorf("%s: diff:\n%s", name, d)
		}
		if name == "lines" && !strings.HasPrefix(d, "@@ line 7\n-       {\"hooks\": [{\"type\": \"command\", \"command\": \"/old/tided agent hook\"}]}\n@@ line 4\n+       {\n") {
			t.Errorf("%s: line numbers are not those of the file as it was:\n%s", name, d)
		}
		if !HasHooks(out, HookEvents) {
			t.Errorf("%s: hooks missing", name)
		}
	}
}

func TestHooksAreAddedAndRemovedAroundOtherHooks(t *testing.T) {
	bin := "/opt/tided/bin/tided"
	settings := "{\n  \"permissions\": {\"allow\": [\"Bash(ls *)\"]},\n  \"hooks\": {\n    \"PostToolUse\": [\n      {\n        \"matcher\": \"Edit|Write\",\n        \"hooks\": [{\"type\": \"command\", \"command\": \"fmt.sh\", \"timeout\": 5}]\n      }\n    ],\n    \"Stop\": [{\"hooks\": [{\"type\": \"command\", \"command\": \"notify.sh\"}]}]\n  }\n}\n"
	for name, doc := range map[string]string{
		"other hooks":  settings,
		"no hooks key": "{\n  \"model\": \"x\"\n}\n",
		"empty hooks":  "{\n  \"hooks\": {}\n}\n",
		"empty file":   "",
		"one line":     `{"hooks":{"PostToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"audit.sh"}]}]}}`,
	} {
		out, steps, err := SetHooks([]byte(doc), HookEvents, bin)
		if err != nil || len(steps) != 2 {
			t.Errorf("%s: steps=%d err=%v", name, len(steps), err)
			continue
		}
		if !HasHooks(out, HookEvents) || HasHooks([]byte(doc), HookEvents) {
			t.Errorf("%s: HasHooks is wrong", name)
		}
		var got struct {
			Hooks map[string][]hookGroup `json:"hooks"`
		}
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, ev := range HookEvents {
			g := got.Hooks[ev]
			if len(g) == 0 || g[0].Matcher != "Bash" || len(g[0].Hooks) != 2 || g[0].Hooks[0].If != "Bash(curl *)" ||
				g[0].Hooks[1].If != "Bash(wget *)" || g[0].Hooks[0].Command != bin+" agent hook" || g[0].Hooks[0].Timeout != 10 {
				t.Errorf("%s: %s group = %+v", name, ev, g)
			}
		}
		if again, steps, err := SetHooks(out, HookEvents, bin); err != nil || len(steps) != 0 || string(again) != string(out) {
			t.Errorf("%s: second run steps=%d err=%v", name, len(steps), err)
		}
		// A new binary path replaces the handlers; it does not add a second set.
		moved, steps, err := SetHooks(out, HookEvents, "/usr/local/bin/tided")
		if err != nil || len(steps) != 4 || strings.Count(string(moved), "agent hook") != 4 || strings.Contains(string(moved), bin) {
			t.Errorf("%s: move steps=%d err=%v\n%s", name, len(steps), err, moved)
		}
		back, steps, err := DeleteHooks(out, HookEvents)
		if err != nil || len(steps) != 2 || HasHooks(back, HookEvents) || strings.Contains(string(back), "agent hook") {
			t.Errorf("%s: delete steps=%d err=%v\n%s", name, len(steps), err, back)
		}
		if name == "other hooks" || name == "one line" {
			// The arrays the installer created stay, empty; everything else is the file as it was.
			was, _, err := DeleteMember(back, []string{"hooks", "PostToolUseFailure"})
			if err != nil || string(was) != doc {
				t.Errorf("%s: install then uninstall changed more than its own entries:\nwant %q\n got %q", name, doc, was)
			}
		}
	}
}

func TestOnlyTidedsOwnHandlersAreRemoved(t *testing.T) {
	doc := `{"hooks":{"PostToolUse":[
  {"matcher":"Bash","hooks":[
    {"type":"command","command":"/a/tided agent hook"},
    {"type":"command","command":"audit.sh /a/tided agent hook"},
    {"type":"command","command":"'/my tools/tided' agent hook"},
    {"type":"command","command":"tided agent hook --verbose"},
    {"type":"command","command":"/a/nottided agent hook"},
    {"type":"command","command":"tided agent hook; rm -rf x"}
  ]},
  {"matcher":"Bash","hooks":[{"type":"command","command":"tided.exe agent hook"}]}
]}}`
	out, steps, err := DeleteHooks([]byte(doc), HookEvents)
	if err != nil || len(steps) != 3 {
		t.Fatalf("steps=%d err=%v", len(steps), err)
	}
	for _, kept := range []string{"audit.sh /a/tided agent hook", "tided agent hook --verbose", "/a/nottided agent hook", "tided agent hook; rm -rf x"} {
		if !strings.Contains(string(out), kept) {
			t.Errorf("a handler that is not TIDED's was removed: %q\n%s", kept, out)
		}
	}
	for _, gone := range []string{`"/a/tided agent hook"`, `'/my tools/tided' agent hook`, "tided.exe agent hook"} {
		if strings.Contains(string(out), gone) {
			t.Errorf("TIDED's handler stayed: %q\n%s", gone, out)
		}
	}
	for name, bad := range map[string]string{
		"hooks is a list":   `{"hooks":[]}`,
		"event is a table":  `{"hooks":{"PostToolUse":{}}}`,
		"comment":           "{\n// x\n\"hooks\":{}}",
		"event named twice": `{"hooks":{"PostToolUse":[],"PostToolUse":[]}}`,
	} {
		if _, _, err := SetHooks([]byte(bad), HookEvents, "tided"); !errors.Is(err, errLeftAlone) {
			t.Errorf("%s: err = %v; want it left alone", name, err)
		}
	}
}

func TestWriteKeepsABackupAndFollowsALink(t *testing.T) {
	now = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	defer func() { now = time.Now }()
	dir := t.TempDir()
	real := filepath.Join(dir, "real", "config.json")
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "config.json")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("no symlinks here")
	}
	target, was, exists, mode, err := readTarget(link)
	if err != nil || !exists || string(was) != "{}\n" || mode != 0o600 {
		t.Fatalf("read: %v exists=%v mode=%v", err, exists, mode)
	}
	backup, err := writeTarget(target, was, []byte("{\"a\":1}\n"), exists, mode, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link was replaced: %v", err)
	}
	if b, _ := os.ReadFile(real); string(b) != "{\"a\":1}\n" {
		t.Errorf("the linked file holds %q", b)
	}
	if fi, _ := os.Stat(real); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", fi.Mode().Perm())
	}
	if !strings.HasSuffix(backup, "config.json.tided-bak-20260102T030405Z") {
		t.Errorf("backup = %s", backup)
	}
	if b, err := os.ReadFile(backup); err != nil || string(b) != "{}\n" {
		t.Errorf("backup holds %q (%v)", b, err)
	}
	if fi, _ := os.Stat(backup); fi.Mode().Perm() != 0o600 {
		t.Errorf("backup mode = %v", fi.Mode().Perm())
	}
	// A file that changed since it was read is left alone.
	if _, err := writeTarget(target, was, []byte("x"), true, mode, 0o644); !errors.Is(err, errLeftAlone) {
		t.Errorf("stale write err = %v", err)
	}
	// A link to a file that is not there is left as it is: a write would replace the link.
	dangling := filepath.Join(dir, "dangling.json")
	if err := os.Symlink(filepath.Join(dir, "gone.json"), dangling); err == nil {
		if _, _, _, _, err := readTarget(dangling); !errors.Is(err, errLeftAlone) {
			t.Errorf("a dangling link: err = %v", err)
		}
	}
	// A new file gets the mode asked for and has no backup.
	fresh := filepath.Join(dir, "new", "deep", "f.json")
	target, was, exists, mode, err = readTarget(fresh)
	if err != nil || exists {
		t.Fatalf("read of a missing file: %v exists=%v", err, exists)
	}
	backup, err = writeTarget(target, was, []byte("{}\n"), exists, mode, 0o600)
	if err != nil || backup != "" {
		t.Fatalf("write new: %v backup=%q", err, backup)
	}
	if fi, _ := os.Stat(fresh); fi.Mode().Perm() != 0o600 {
		t.Errorf("new file mode = %v", fi.Mode().Perm())
	}
	if entries, _ := os.ReadDir(filepath.Dir(fresh)); len(entries) != 1 {
		t.Errorf("a temporary file was left behind: %v", entries)
	}
	if _, _, _, _, err := readTarget(dir); err == nil {
		t.Error("a directory was read as a file")
	}
}

// An entry that was put first and is taken out again leaves the next entry with the white space
// it had, whatever indentation the file's other lines use.
func TestFirstEntryComesOutWithItsOwnLineStart(t *testing.T) {
	for name, was := range map[string]string{
		"a neighbour indented further": "{\n  \"mcpServers\": {\n      \"github\": {}\n  }\n}\n",
		"a neighbour on a tab":         "{\n  \"mcpServers\": {\n\t\"github\": {},\n\t\"z\": 1\n  }\n}\n",
		"CR LF":                        "{\r\n  \"mcpServers\": {\r\n        \"github\": {}\r\n  }\r\n}\r\n",
		"one line":                     `{"mcpServers": {"github": {}, "z": 1}}`,
		"one line, compact":            `{"mcpServers":{"github":{}}}`,
	} {
		out, changed, err := SetMember([]byte(was), serverPath, tidedServer)
		if err != nil || !changed {
			t.Errorf("%s: set changed=%v err=%v", name, changed, err)
			continue
		}
		back, changed, err := DeleteMember(out, serverPath)
		if err != nil || !changed || string(back) != was {
			t.Errorf("%s: delete changed=%v err=%v\nwant %q\n got %q", name, changed, err, was, back)
		}
	}
	// The same holds for an entry the user put first by hand.
	hand := "{\n  \"mcpServers\": {\n    \"tided\": {\"command\": \"t\"},\n        \"github\": {}\n  }\n}\n"
	back, _, err := DeleteMember([]byte(hand), serverPath)
	if err != nil || string(back) != "{\n  \"mcpServers\": {\n        \"github\": {}\n  }\n}\n" {
		t.Errorf("an entry first by hand: %v\n%q", err, back)
	}
	// A hook group put first in an array comes out the same way.
	settings := "{\n  \"hooks\": {\n    \"PostToolUse\": [\n            {\"matcher\": \"Edit\", \"hooks\": []}\n    ]\n  }\n}\n"
	with, steps, err := SetHooks([]byte(settings), []string{"PostToolUse"}, "/opt/bin/tided")
	if err != nil || len(steps) == 0 {
		t.Fatalf("set hooks: %v", err)
	}
	if back, _, err := DeleteHooks(with, []string{"PostToolUse"}); err != nil || string(back) != settings {
		t.Errorf("hook group: %v\n%q", err, back)
	}
}

// A handler whose first word assigns a variable runs the program named by its second word, so it
// is not TIDED's, and uninstall leaves it.
func TestAHandlerBehindAnAssignmentIsNotTideds(t *testing.T) {
	for _, command := range []string{"LOG=/x/tided agent hook", "A=1 tided agent hook", "_x=/opt/tided agent hook"} {
		if isTidedHook(command) {
			t.Errorf("%q was read as TIDED's handler", command)
		}
	}
	for _, command := range []string{"tided agent hook", "/opt/a=b/tided agent hook", "'/opt/t i/tided' agent hook", "1=2/tided agent hook"} {
		if !isTidedHook(command) {
			t.Errorf("%q was not read as TIDED's handler", command)
		}
	}
	doc := `{"hooks":{"PostToolUse":[{"hooks":[{"command":"LOG=/x/tided agent hook"}]}]}}`
	if out, steps, err := DeleteHooks([]byte(doc), HookEvents); err != nil || len(steps) != 0 || string(out) != doc {
		t.Errorf("uninstall changed another program's handler: %v\n%s", err, out)
	}
}
