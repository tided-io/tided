package attach

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type server struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

var tidedServer = server{Command: "tided", Args: []string{"mcp", "-default-project", "notes"}}
var serverPath = []string{"mcpServers", "tided"}

func TestSetMemberChangesOnlyItsOwnEntry(t *testing.T) {
	for name, doc := range map[string]string{
		"two-space indent": "{\n  \"mcpServers\": {\n    \"other\": {\n      \"command\": \"x\",\n      \"env\": {\"KEY\": \"s3cret\", \"N\": 1.0, \"BIG\": 12345678901234567890}\n    }\n  },\n  \"zeta\": [1, 2,3],\n  \"alpha\": \"<b>&amp;</b>\"\n}\n",
		"tab indent":       "{\n\t\"mcpServers\": {\n\t\t\"other\": {\"command\": \"x\"}\n\t}\n}\n",
		"CR LF line ends":  "{\r\n  \"mcpServers\": {\r\n    \"other\": {\"command\": \"x\"}\r\n  }\r\n}\r\n",
		"one line":         `{"mcpServers":{"other":{"command":"x","args":["a b"]}},"k":1e3}`,
		"no trailing line": "{\n  \"mcpServers\": {\n    \"other\": {\"command\": \"x\"}\n  }\n}",
		"empty servers":    "{\n  \"mcpServers\": {},\n  \"k\": true\n}\n",
		"no servers key":   "{\n  \"k\": true\n}\n",
		"empty object":     "{}\n",
	} {
		out, changed, err := SetMember([]byte(doc), serverPath, tidedServer)
		if err != nil || !changed {
			t.Errorf("%s: changed=%v err=%v", name, changed, err)
			continue
		}
		var got struct {
			MCP map[string]server `json:"mcpServers"`
		}
		if err := json.Unmarshal(out, &got); err != nil || got.MCP["tided"].Command != "tided" || len(got.MCP["tided"].Args) != 3 {
			t.Errorf("%s: result does not hold the entry: %v\n%s", name, err, out)
		}
		if strings.Contains(doc, "\r\n") != strings.Contains(string(out), "\r\n") || strings.Contains(strings.ReplaceAll(string(out), "\r\n", ""), "\n") && strings.Contains(doc, "\r\n") {
			t.Errorf("%s: line ends changed:\n%q", name, out)
		}
		// Every line of the file as it was is still there, in order.
		rest := string(out)
		for _, line := range strings.Split(strings.TrimRight(doc, "\r\n"), "\n") {
			line = strings.TrimRight(line, "\r")
			if name == "empty servers" || name == "empty object" || name == "one line" {
				break // the container that received the entry is the one line that changes
			}
			i := strings.Index(rest, line)
			if i < 0 {
				t.Errorf("%s: the line %q is gone or moved:\n%s", name, line, out)
				break
			}
			rest = rest[i+len(line):]
		}
		// A second run changes nothing.
		again, changed, err := SetMember(out, serverPath, tidedServer)
		if err != nil || changed || string(again) != string(out) {
			t.Errorf("%s: second run changed=%v err=%v", name, changed, err)
		}
		// Taking the entry out again restores the file when it had other servers.
		back, changed, err := DeleteMember(out, serverPath)
		if err != nil || !changed {
			t.Errorf("%s: delete changed=%v err=%v", name, changed, err)
			continue
		}
		if strings.Contains(doc, `"other"`) && string(back) != doc {
			t.Errorf("%s: install then uninstall is not the file as it was:\nwant %q\n got %q", name, doc, back)
		}
		if strings.Contains(string(back), "tided") {
			t.Errorf("%s: the entry is still there after delete:\n%s", name, back)
		}
	}
}

func TestSetMemberReplacesItsOwnEntryInPlace(t *testing.T) {
	doc := "{\n  \"mcpServers\": {\n    \"a\": {\"command\": \"a\"},\n    \"tided\": {\"command\": \"/old/tided\", \"args\": [\"mcp\"]},\n    \"z\": {\"command\": \"z\"}\n  }\n}\n"
	out, changed, err := SetMember([]byte(doc), serverPath, tidedServer)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if !strings.Contains(string(out), "\"a\": {\"command\": \"a\"},\n    \"tided\": {") || !strings.Contains(string(out), "},\n    \"z\": {\"command\": \"z\"}\n") {
		t.Fatalf("the neighbours moved:\n%s", out)
	}
	if strings.Contains(string(out), "/old/tided") {
		t.Fatalf("the old entry is still there:\n%s", out)
	}
	back, _, err := DeleteMember(out, serverPath)
	if err != nil || string(back) != "{\n  \"mcpServers\": {\n    \"a\": {\"command\": \"a\"},\n    \"z\": {\"command\": \"z\"}\n  }\n}\n" {
		t.Fatalf("delete of a middle entry: %v\n%s", err, back)
	}
	last := "{\"mcpServers\":{\"a\":1,\"tided\":2}}"
	if back, _, err := DeleteMember([]byte(last), serverPath); err != nil || string(back) != "{\"mcpServers\":{\"a\":1}}" {
		t.Fatalf("delete of a last entry: %v %s", err, back)
	}
}

func TestSetMemberFollowsTheLayoutOfTheContainer(t *testing.T) {
	// A container written on one line inside a file of many lines gets its new member on that
	// line, and its neighbour keeps every byte.
	doc := "{\n  \"model\": \"x\",\n  \"mcpServers\": {\"other\": {\"command\": \"x\"}}\n}\n"
	out, changed, err := SetMember([]byte(doc), serverPath, tidedServer)
	want := "{\n  \"model\": \"x\",\n  \"mcpServers\": {\"tided\": {\"command\":\"tided\",\"args\":[\"mcp\",\"-default-project\",\"notes\"]}, \"other\": {\"command\": \"x\"}}\n}\n"
	if err != nil || !changed || string(out) != want {
		t.Fatalf("changed=%v err=%v\n%s", changed, err, out)
	}
	if back, _, err := DeleteMember(out, serverPath); err != nil || string(back) != doc {
		t.Fatalf("round trip: %v\n%q", err, back)
	}
}

func TestSetMemberStartsANewFile(t *testing.T) {
	out, changed, err := SetMember(nil, serverPath, tidedServer)
	want := "{\n  \"mcpServers\": {\n    \"tided\": {\n      \"command\": \"tided\",\n      \"args\": [\n        \"mcp\",\n        \"-default-project\",\n        \"notes\"\n      ]\n    }\n  }\n}\n"
	if err != nil || !changed || string(out) != want {
		t.Fatalf("changed=%v err=%v\n%s", changed, err, out)
	}
}

func TestAFileThatIsNotUnderstoodIsLeftAlone(t *testing.T) {
	for name, doc := range map[string]string{
		"a comment":              "{\n  // servers\n  \"mcpServers\": {}\n}\n",
		"a trailing comma":       "{\"mcpServers\": {},}",
		"a byte order mark":      "\xef\xbb\xbf{\"mcpServers\": {}}",
		"an array at the root":   "[{\"mcpServers\": {}}]",
		"servers is not a table": "{\"mcpServers\": []}",
		"the key twice":          "{\"mcpServers\": {\"a\": 1}, \"mcpServers\": {\"b\": 2}}",
		"the entry twice":        "{\"mcpServers\": {\"tided\": 1, \"tided\": 2}}",
		"cut short":              "{\"mcpServers\": {",
		"not json":               "command = \"tided\"\n",
	} {
		if out, _, err := SetMember([]byte(doc), serverPath, tidedServer); !errors.Is(err, errLeftAlone) {
			t.Errorf("%s: set err = %v, out = %q; want it left alone", name, err, out)
		}
		if out, _, err := DeleteMember([]byte(doc), serverPath); !errors.Is(err, errLeftAlone) {
			t.Errorf("%s: delete err = %v, out = %q; want it left alone", name, err, out)
		}
	}
	// A file with nothing of TIDED's in it is not changed by a delete.
	doc := "{\"mcpServers\": {\"other\": 1}}"
	if out, changed, err := DeleteMember([]byte(doc), serverPath); err != nil || changed || string(out) != doc {
		t.Errorf("delete with no entry: changed=%v err=%v", changed, err)
	}
}

func TestStringsThatLookLikeStructureAreRead(t *testing.T) {
	doc := "{\n  \"note\": \"a } and a ] and a \\\" and , \\\\\",\n  \"mcpServers\": {\n    \"o}ther\": {\"args\": [\"{\", \"]\", \"\\\\\\\"\"]}\n  }\n}\n"
	out, changed, err := SetMember([]byte(doc), serverPath, tidedServer)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	back, _, err := DeleteMember(out, serverPath)
	if err != nil || string(back) != doc {
		t.Fatalf("round trip: %v\nwant %q\n got %q", err, doc, back)
	}
}
