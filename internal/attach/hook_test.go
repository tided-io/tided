package attach

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestPlainGetReadsOneRequestWithNoCredential(t *testing.T) {
	for line, want := range map[string]string{
		`curl https://example.org/a`:                                          "https://example.org/a",
		`curl -sSL https://example.org/a`:                                     "https://example.org/a",
		`curl -fsSL -o /tmp/x.html 'https://example.org/a?b=1&c=2'`:           "https://example.org/a?b=1&c=2",
		`curl -so/dev/null -w '%{http_code}' https://example.org/a`:           "https://example.org/a",
		`curl -s -H 'Accept: text/html' -A 'Mozilla/5.0' https://example.org`: "https://example.org",
		`curl --silent --max-time 20 --url https://example.org/a`:             "https://example.org/a",
		`curl --max-time=20 -X GET -i https://example.org/a`:                  "https://example.org/a",
		`/usr/bin/curl -L --compressed https://example.org/a`:                 "https://example.org/a",
		`wget -qO- https://example.org/a`:                                     "https://example.org/a",
		`wget -q -O - https://example.org/a`:                                  "https://example.org/a",
		`wget -nv --timeout=10 --header='Accept: */*' https://example.org/a`:  "https://example.org/a",
		`wget -S https://example.org/a -O /tmp/x`:                             "https://example.org/a",
	} {
		got, ok := plainGet(line)
		if !ok || got.url != want {
			t.Errorf("%q: got %q ok=%v, want %q", line, got.url, ok, want)
		}
	}
	for _, line := range []string{
		`curl -H 'Authorization: Bearer abc' https://example.org/a`,
		`curl -H 'Cookie: s=1' https://example.org/a`,
		`curl -H 'X-Api-Key: abc' https://example.org/a`,
		`curl -u me:pw https://example.org/a`,
		`curl -b jar.txt https://example.org/a`,
		`curl -X POST https://example.org/a`,
		`curl -d a=1 https://example.org/a`,
		`curl --data-raw '{}' https://example.org/a`,
		`curl -F f=@x https://example.org/a`,
		`curl -T file https://example.org/a`,
		`curl -I https://example.org/a`,
		`curl -x http://proxy:8080 https://example.org/a`,
		`curl -K conf https://example.org/a`,
		`curl --resolve example.org:443:10.0.0.1 https://example.org/a`,
		`curl https://example.org/a https://example.org/b`,
		`curl -s`,
		`curl -o`,
		`curl --no-such-option https://example.org/a`,
		`curl --silent=yes https://example.org/a`,
		`curl -- https://example.org/a`,
		`curl https://example.org/a | jq .`,
		`curl -s https://example.org/a > out.html`,
		`curl "$URL"`,
		`cd /tmp && curl https://example.org/a`,
		`wget -r https://example.org/`,
		`wget -i urls.txt`,
		`wget --post-data=a=1 https://example.org/a`,
		`wget --user=me --password=pw https://example.org/a`,
		`wget --load-cookies c.txt https://example.org/a`,
		`http https://example.org/a`,
		`python3 -c 'import urllib'`,
		`echo curl https://example.org/a`,
	} {
		if got, ok := plainGet(line); ok {
			t.Errorf("%q was read as a plain GET of %q", line, got.url)
		}
	}
}

func hookRun(t *testing.T, event map[string]any) string {
	t.Helper()
	in, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	Hook(bytes.NewReader(in), &out, HookDeps{
		Bin: "/opt/t i/tided",
		ThinShell: func(body []byte) bool {
			return bytes.Contains(body, []byte("<script")) && !bytes.Contains(body, []byte("<p>"))
		},
	})
	return out.String()
}

func bash(event, command string, response map[string]any, more ...any) map[string]any {
	ev := map[string]any{"hook_event_name": event, "tool_name": "Bash", "tool_input": map[string]any{"command": command}}
	if response != nil {
		ev["tool_response"] = response
	}
	for i := 0; i+1 < len(more); i += 2 {
		ev[more[i].(string)] = more[i+1]
	}
	return ev
}

func TestHookSpeaksWhenAPlainFetchCameBackBlocked(t *testing.T) {
	shell := "<!doctype html><html><head><script src=a.js></script></head><body><div id=root></div></body></html>"
	page := "<!doctype html><html><head><script src=a.js></script></head><body><p>text</p></body></html>"
	for name, ev := range map[string]map[string]any{
		"exit code above zero":         bash("PostToolUseFailure", "curl -fsS 'https://example.org/a b'", nil, "error", "Exit code 22\ncurl: (22) The requested URL returned error: 403"),
		"a timeout":                    bash("PostToolUseFailure", "curl -s https://example.org/a%20b", nil, "error", "Command timed out after 2m 0s"),
		"status line in the output":    bash("PostToolUse", "curl -si https://example.org/a%20b", map[string]any{"stdout": "HTTP/2 301 \nlocation: /b\n\nHTTP/2 403 \ncontent-type: text/html\n\n<html>no</html>"}),
		"status line on stderr":        bash("PostToolUse", "curl -sv https://example.org/a%20b", map[string]any{"stdout": "", "stderr": "> GET /a HTTP/2\n< HTTP/1.1 429 Too Many Requests\n< retry-after: 5\n"}),
		"the status asked for":         bash("PostToolUse", "curl -s -o /dev/null -w '%{http_code}\\n' https://example.org/a%20b", map[string]any{"stdout": "403\n"}),
		"a script shell":               bash("PostToolUse", "curl -sL https://example.org/a%20b", map[string]any{"stdout": shell}),
		"wget that failed":             bash("PostToolUseFailure", "wget -qO- https://example.org/a%20b", nil, "error", "Exit code 8"),
		"wget with server response":    bash("PostToolUse", "wget -S -O /tmp/x https://example.org/a%20b", map[string]any{"stdout": "", "stderr": "  HTTP/1.1 503 Service Unavailable\n"}),
		"response given as one string": {"hook_event_name": "PostToolUse", "tool_name": "Bash", "tool_input": map[string]any{"command": "curl -si https://example.org/a%20b"}, "tool_response": "HTTP/1.1 403 Forbidden\n"},
	} {
		out := hookRun(t, ev)
		var got hookOutput
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Errorf("%s: output %q: %v", name, out, err)
			continue
		}
		if got.Specific.Event != ev["hook_event_name"] {
			t.Errorf("%s: event = %q", name, got.Specific.Event)
		}
		if !strings.Contains(got.Specific.Context, "`'/opt/t i/tided' fetch https://example.org/a%20b -auto`") || !strings.Contains(got.Specific.Context, "tided_fetch") {
			t.Errorf("%s: context = %q", name, got.Specific.Context)
		}
		if len(got.Specific.Context) > 1000 || strings.Count(out, "\n") != 1 {
			t.Errorf("%s: output is not one short object: %q", name, out)
		}
	}
	for name, ev := range map[string]map[string]any{
		"a page that arrived":         bash("PostToolUse", "curl -sL https://example.org/a", map[string]any{"stdout": page}),
		"a shell cut short":           bash("PostToolUse", "curl -sL https://example.org/a", map[string]any{"stdout": strings.TrimSuffix(shell, "</body></html>")}),
		"status 200":                  bash("PostToolUse", "curl -si https://example.org/a", map[string]any{"stdout": "HTTP/2 403 \n\nHTTP/2 200 \n\n" + page}),
		"the status asked for is 200": bash("PostToolUse", "curl -s -o /dev/null -w '%{http_code}' https://example.org/a", map[string]any{"stdout": "200"}),
		"a number that is not asked":  bash("PostToolUse", "curl -s https://example.org/a", map[string]any{"stdout": "503"}),
		"json output":                 bash("PostToolUse", "curl -s https://example.org/a.json", map[string]any{"stdout": `{"status": 403}`}),
		"interrupted by the user":     bash("PostToolUseFailure", "curl -s https://example.org/a", nil, "error", "Exit code 130", "is_interrupt", true),
		"interrupted response":        bash("PostToolUse", "curl -si https://example.org/a", map[string]any{"stdout": "HTTP/2 403 \n", "interrupted": true}),
		"a credential":                bash("PostToolUseFailure", "curl -H 'Authorization: Bearer x' https://example.org/a", nil, "error", "Exit code 22"),
		"a pipeline":                  bash("PostToolUseFailure", "curl -s https://example.org/a | jq .", nil, "error", "Exit code 22"),
		"a host on this machine":      bash("PostToolUseFailure", "curl -s http://localhost:8080/a", nil, "error", "Exit code 7"),
		"a private address":           bash("PostToolUseFailure", "curl -s http://10.0.0.5/a", nil, "error", "Exit code 7"),
		"a private address in hex":    bash("PostToolUseFailure", "curl -s http://0x7f.1/a", nil, "error", "Exit code 7"),
		"a single-label host":         bash("PostToolUseFailure", "curl -s http://intranet/a", nil, "error", "Exit code 6"),
		"a metadata host":             bash("PostToolUseFailure", "curl -s http://169.254.169.254/latest", nil, "error", "Exit code 7"),
		"credentials in the address":  bash("PostToolUseFailure", "curl -s https://me:pw@example.org/a", nil, "error", "Exit code 22"),
		"not a web address":           bash("PostToolUseFailure", "curl -s ftp://example.org/a", nil, "error", "Exit code 22"),
		"another tool":                {"hook_event_name": "PostToolUseFailure", "tool_name": "WebFetch", "tool_input": map[string]any{"command": "curl -s https://example.org/a"}, "error": "Exit code 22"},
		"another event":               bash("PreToolUse", "curl -s https://example.org/a", nil),
		"another program":             bash("PostToolUseFailure", "git fetch https://example.org/a", nil, "error", "Exit code 1"),
		"an address longer than 2048": bash("PostToolUseFailure", "curl -s https://example.org/"+strings.Repeat("a", 2100), nil, "error", "Exit code 22"),
	} {
		if out := hookRun(t, ev); out != "" {
			t.Errorf("%s: the hook spoke: %s", name, out)
		}
	}
	// Input that is not the event, or is more than the hook reads, gets no answer.
	for name, in := range map[string]string{
		"not json": "curl https://example.org", "empty": "", "an array": "[]",
		"too large": `{"hook_event_name":"PostToolUseFailure","tool_name":"Bash","tool_input":{"command":"curl https://example.org/a"},"error":"` + strings.Repeat("x", MaxHookInput) + `"}`,
	} {
		var out bytes.Buffer
		Hook(strings.NewReader(in), &out, HookDeps{})
		if out.Len() != 0 {
			t.Errorf("%s: the hook spoke: %s", name, out.String())
		}
	}
}

// A quoted line break in an option's value is a second header to curl, and an assignment in
// front of the program makes the next word the program: neither is one plain request.
func TestPlainGetRefusesControlCharactersAndAssignments(t *testing.T) {
	for _, line := range []string{
		"curl -s -H 'Accept: */*\r\nAuthorization: Bearer s3cret' https://example.org/a",
		"curl -s -H \"Accept: */*\r\nAuthorization: Bearer s3cret\" https://example.org/a",
		"curl -s -A 'agent\r\nAuthorization: Bearer s3cret' https://example.org/a",
		"curl -s -e 'https://example.org/\nCookie: a=b' https://example.org/a",
		"curl -s -H 'Accept:\ttext/html' https://example.org/a",
		"curl -s 'https://example.org/a\x00'",
		"curl -s https://example.org/a\x7f",
		"TOKEN=s3cret curl -s https://example.org/a",
	} {
		if got, ok := plainGet(line); ok {
			t.Errorf("%q was read as a plain GET of %q", line, got.url)
		}
	}
	if got, ok := plainGet("curl\t-s  https://example.org/a"); !ok || got.url != "https://example.org/a" {
		t.Errorf("a tab between words: %+v %v", got, ok)
	}
}

// A request whose address carries a credential is the caller's own business with that service:
// the hook says nothing, so the address is not repeated and not handed to the keeper.
func TestHookStaysSilentForACredentialInTheAddress(t *testing.T) {
	for _, address := range []string{
		"https://api.example.org/v1?access_token=s3cret",
		"https://api.example.org/v1?page=2&API_KEY=abc",
		"https://api.example.org/v1?apikey=abc",
		"https://api.example.org/v1?X-Amz-Signature=abc&X-Amz-Expires=60",
		"https://api.example.org/v1?sig=abc",
		"https://api.example.org/v1?client_secret=abc",
		"https://api.example.org/v1?auth=abc",
		"https://api.example.org/v1?password=abc",
		"https://api.example.org/v1?sessionid=abc",
		"https://api.example.org/v1?%74oken=abc",
		"https://api.example.org/v1?%zz=abc",
		"https://api.example.org/v1?t=0123456789abcdef0123456789abcdef",
		"https://api.example.org/v1?page=2;jwt=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.abcdefghij",
		"https://user:pw@example.org/a",
	} {
		if out := hookRun(t, bash("PostToolUseFailure", "curl -s '"+address+"'", nil)); out != "" {
			t.Errorf("%s: the hook spoke:\n%s", address, out)
		}
	}
	for _, address := range []string{
		"https://example.org/search?q=tide+tables&page=2",
		"https://example.org/item?id=4411",
		"https://example.org/dl/?mode=json",
		"https://example.org/watch?v=dQw4w9WgXcQ&t=42s",
		"https://example.org/a?flag",
	} {
		if out := hookRun(t, bash("PostToolUseFailure", "curl -s '"+address+"'", nil)); !strings.Contains(out, address) {
			t.Errorf("%s: the hook said %q", address, out)
		}
	}
}
