package mcpserver

import (
	"context"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func toolsOf(t *testing.T, sess *mcp.ClientSession) map[string]string {
	t.Helper()
	res, err := sess.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	out := map[string]string{}
	for _, tool := range res.Tools {
		out[tool.Name] = tool.Description
	}
	return out
}

func sortedKeys(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, " ")
}

// An instruction that tells a model what to leave alone is weaker than one that says what to do,
// so the routing text is written without these words.
var negationRE = regexp.MustCompile(`(?i)\b(never|don't|do not|must not|avoid|won't|shouldn't|cannot|can't)\b`)

func TestDefaultServerOffersSixReadToolsAndSaysHowToFetchFromAShell(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	sess, closeFn := connectInMemory(t, "docs-site", "harness")
	defer closeFn()

	tools := toolsOf(t, sess)
	if got, want := sortedKeys(tools), "tided_diff tided_grep tided_list tided_read tided_removals tided_versions"; got != want {
		t.Fatalf("tools = %s, want %s", got, want)
	}
	ins := sess.InitializeResult().Instructions
	for _, want := range []string{`"docs-site"`, "tided_list", "tided_read", "tided_grep", "<tided-data>", "tided fetch <url> -auto -json", "403"} {
		if !strings.Contains(ins, want) {
			t.Errorf("instructions lack %q:\n%s", want, ins)
		}
	}
	if strings.Contains(ins, "tided_fetch") {
		t.Errorf("a server without the fetch tool names it in its instructions:\n%s", ins)
	}
	if len(ins) == 0 || len(ins) > maxInstructionBytes {
		t.Errorf("instructions are %d bytes, want 1..%d", len(ins), maxInstructionBytes)
	}
}

func TestRoutingTextNamesASituationAndSaysWhatToDo(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	sess, closeFn := connectInMemory(t, "p", "harness")
	defer closeFn()

	descs := toolsOf(t, sess)
	descs["tided_fetch"] = descFetch
	for name, desc := range descs {
		if !strings.Contains(desc, "Call it") {
			t.Errorf("%s: the description names no situation to call it in:\n%s", name, desc)
		}
		if m := negationRE.FindString(desc); m != "" {
			t.Errorf("%s: the description says %q; say what to do:\n%s", name, m, desc)
		}
	}
	for _, fetch := range []bool{false, true} {
		ins := Instructions("p", fetch, "")
		if m := negationRE.FindString(ins); m != "" {
			t.Errorf("instructions (fetch=%v) say %q; say what to do:\n%s", fetch, m, ins)
		}
	}
}

func TestInstructionsStayBoundedWithALongOperatorNote(t *testing.T) {
	note := strings.Repeat("höst.example ", 400)
	ins := Instructions("p", true, note)
	if len(ins) > maxInstructionBytes {
		t.Fatalf("instructions are %d bytes, above %d", len(ins), maxInstructionBytes)
	}
	if !strings.Contains(ins, "call tided_fetch with its URL") {
		t.Fatalf("the routing sentence was cut to make room for the note:\n%s", ins)
	}
	for i, r := range ins {
		if r == '\uFFFD' {
			t.Fatalf("the cut split a character at byte %d", i)
		}
	}
}
