package attach

import (
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/tided-io/tided/internal/netguard"
	"github.com/tided-io/tided/internal/weburl"
)

// The hook is a Claude Code command for PostToolUse and PostToolUseFailure on the Bash tool
// (docs/design/agent-attach.md §3.7). It reads the event on stdin and, when the command was one
// plain GET with curl or wget that came back blocked, writes one object that adds a line of
// context naming the call to make. In every other case it writes nothing. It makes no request.

// MaxHookInput is the most the hook reads from stdin.
const MaxHookInput = 4 << 20

const maxHookURL = 2048

// HookDeps are what the hook takes from the rest of the binary.
type HookDeps struct {
	// ThinShell reports whether a body is an HTML document that reads as a script shell.
	ThinShell func(body []byte) bool
	// Bin is the command a shell runs TIDED by.
	Bin string
}

type hookEvent struct {
	Event       string          `json:"hook_event_name"`
	Tool        string          `json:"tool_name"`
	Input       json.RawMessage `json:"tool_input"`
	Response    json.RawMessage `json:"tool_response"`
	Error       string          `json:"error"`
	IsInterrupt bool            `json:"is_interrupt"`
}

type hookOutput struct {
	Specific struct {
		Event   string `json:"hookEventName"`
		Context string `json:"additionalContext"`
	} `json:"hookSpecificOutput"`
}

// Hook reads one event from stdin and writes at most one object to stdout.
func Hook(stdin io.Reader, stdout io.Writer, deps HookDeps) {
	raw, err := io.ReadAll(io.LimitReader(stdin, MaxHookInput+1))
	if err != nil || len(raw) > MaxHookInput {
		return
	}
	var ev hookEvent
	if json.Unmarshal(raw, &ev) != nil {
		return
	}
	text := hookContext(ev, deps)
	if text == "" {
		return
	}
	var out hookOutput
	out.Specific.Event, out.Specific.Context = ev.Event, text
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(out)
}

func hookContext(ev hookEvent, deps HookDeps) string {
	if ev.Tool != "Bash" || (ev.Event != "PostToolUse" && ev.Event != "PostToolUseFailure") {
		return ""
	}
	var input struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(ev.Input, &input) != nil {
		return ""
	}
	get, ok := plainGet(input.Command)
	if !ok {
		return ""
	}
	u, err := weburl.Parse(get.url)
	if err != nil || len(u.String()) > maxHookURL || !publicHost(u.Hostname()) || queryCredential(u.RawQuery) {
		return ""
	}
	stdout, stderr, interrupted := responseText(ev.Response)
	if ev.IsInterrupt || interrupted {
		return ""
	}
	if !blocked(ev, get, stdout, stderr, deps.ThinShell) {
		return ""
	}
	bin := deps.Bin
	if bin == "" {
		bin = "tided"
	}
	call := joinCommand([]string{bin, "fetch", u.String(), "-auto"})
	return "TIDED reads this page with a typed result: it checks robots.txt, paces the request and answers with an outcome and one next step. " +
		"Run `" + call + "`, or call the tided_fetch tool with the same url when this session has it, then follow the `next` value of the answer."
}

// credentialNames are the fragments by which a query parameter's name says that its value is a
// credential, as header names do in plainHeaders: api_key, access_token, client_secret,
// X-Amz-Signature, sig, auth, password, sessionid.
var credentialNames = []string{"key", "token", "secret", "sig", "auth", "pass", "cred", "session"}

// maxPlainValue is the longest query value the hook reads as a plain one. A longer value has the
// size of a token whatever its name is.
const maxPlainValue = 31

// queryCredential reports whether a URL's query looks like it carries a credential: a parameter
// named as one, or a value of token size. Such a request is the caller's own business with that
// service. The hook stays silent for it, so the address is not repeated and not handed to the
// keeper, which stores the address of every page it reads.
func queryCredential(rawQuery string) bool {
	for _, pair := range strings.FieldsFunc(rawQuery, func(r rune) bool { return r == '&' || r == ';' }) {
		name, value, _ := strings.Cut(pair, "=")
		if len(value) > maxPlainValue {
			return true
		}
		plain, err := url.QueryUnescape(name)
		if err != nil {
			return true
		}
		plain = strings.ToLower(plain)
		for _, fragment := range credentialNames {
			if strings.Contains(plain, fragment) {
				return true
			}
		}
	}
	return false
}

// publicHost reports whether host is a name of several labels or an address literal the keeper
// would request. A single-label name and a private, loopback or metadata address are local to
// the machine or its network, where the command's own result is the answer.
func publicHost(host string) bool {
	if netguard.ValidateHost(host, netguard.DefaultPolicy()) != nil {
		return false
	}
	return strings.Contains(strings.TrimSuffix(host, "."), ".") || strings.Contains(host, ":")
}

func responseText(raw json.RawMessage) (stdout, stderr string, interrupted bool) {
	var obj struct {
		Stdout      string `json:"stdout"`
		Stderr      string `json:"stderr"`
		Interrupted bool   `json:"interrupted"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return obj.Stdout, obj.Stderr, obj.Interrupted
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, "", false
	}
	return "", "", false
}

var statusLine = regexp.MustCompile(`(?m)^[<\s]*HTTP/[0-9](?:\.[0-9])? ([1-5][0-9][0-9])(?:\s|$)`)

// lastStatus returns the status of the last HTTP status line in text, 0 when it holds none.
func lastStatus(text string) int {
	all := statusLine.FindAllStringSubmatch(text, -1)
	if len(all) == 0 {
		return 0
	}
	n, _ := strconv.Atoi(all[len(all)-1][1])
	return n
}

// blocked reports whether the event shows a fetch that did not return the page.
func blocked(ev hookEvent, get getCommand, stdout, stderr string, thinShell func([]byte) bool) bool {
	if ev.Event == "PostToolUseFailure" {
		return true // the command failed and the user did not interrupt it
	}
	if lastStatus(stdout) >= 400 || lastStatus(stderr) >= 400 || lastStatus(ev.Error) >= 400 {
		return true
	}
	if get.printsStatus {
		// The command asked for the status alone, and it is the last thing printed.
		tail := strings.TrimSpace(stdout)
		if len(tail) >= 3 {
			if n, err := strconv.Atoi(tail[len(tail)-3:]); err == nil && n >= 400 && n <= 599 {
				return true
			}
		}
	}
	// A page cut short by the harness has no end tag; a shell is small and arrives whole.
	body := []byte(stdout)
	if thinShell != nil && bytes.Contains(bytes.ToLower(body), []byte("</html>")) && thinShell(body) {
		return true
	}
	return false
}

// getCommand is a command line read as one plain GET.
type getCommand struct {
	url          string
	printsStatus bool // curl -w with the status code as its whole format
}

// option tables: an option is plain when it changes how the answer is shown, saved or timed and
// the request stays one GET of the URL with no credentials. The value is whether it takes one.
var curlShort = map[byte]bool{
	's': false, 'S': false, 'L': false, 'i': false, 'f': false, 'v': false, 'k': false, '4': false,
	'6': false, 'g': false, 'N': false, '#': false, 'O': false, 'J': false,
	'o': true, 'm': true, 'A': true, 'H': true, 'w': true, 'e': true, 'X': true, 'D': true,
}

var curlLong = map[string]bool{
	"silent": false, "show-error": false, "location": false, "include": false, "fail": false,
	"fail-with-body": false, "verbose": false, "insecure": false, "ipv4": false, "ipv6": false,
	"compressed": false, "globoff": false, "no-buffer": false, "progress-bar": false,
	"no-progress-meter": false, "http1.1": false, "http2": false, "remote-name": false,
	"remote-header-name": false, "create-dirs": false,
	"output": true, "max-time": true, "connect-timeout": true, "user-agent": true, "header": true,
	"write-out": true, "referer": true, "request": true, "dump-header": true, "retry": true,
	"retry-delay": true, "retry-max-time": true, "max-redirs": true, "url": true, "output-dir": true,
}

var wgetShort = map[byte]bool{
	'q': false, 'v': false, 'S': false, 'c': false, 'N': false, '4': false, '6': false,
	'O': true, 'o': true, 'a': true, 'T': true, 't': true, 'U': true, 'P': true, 'w': true,
}

var wgetLong = map[string]bool{
	"quiet": false, "no-verbose": false, "verbose": false, "server-response": false, "continue": false,
	"timestamping": false, "no-clobber": false, "inet4-only": false, "inet6-only": false,
	"no-check-certificate": false, "content-on-error": false, "show-progress": false,
	"output-document": true, "output-file": true, "append-output": true, "timeout": true, "tries": true,
	"user-agent": true, "header": true, "directory-prefix": true, "max-redirect": true,
	"connect-timeout": true, "read-timeout": true, "dns-timeout": true, "wait": true, "waitretry": true,
}

// plainHeaders are request headers that describe the client and carry no credential.
var plainHeaders = map[string]bool{
	"accept": true, "accept-language": true, "accept-encoding": true, "user-agent": true,
	"cache-control": true, "pragma": true, "dnt": true, "referer": true, "connection": true,
	"upgrade-insecure-requests": true,
}

// plainGet reads line as one curl or wget command that makes one GET of one URL with options
// from the tables above. Anything else (a pipeline, a second URL, a body, a credential, a proxy,
// an option this file does not list) is not read, and the hook stays silent for it.
func plainGet(line string) (getCommand, bool) {
	words, simple := splitCommand(line)
	if !simple {
		return getCommand{}, false
	}
	var short map[byte]bool
	var long map[string]bool
	program := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.ReplaceAll(words[0], `\`, "/"))), ".exe")
	switch program {
	case "curl":
		short, long = curlShort, curlLong
	case "wget":
		short, long = wgetShort, wgetLong
	default:
		return getCommand{}, false
	}
	var get getCommand
	urls := 0
	setValue := func(name, value string) bool {
		switch name {
		case "H", "header":
			key, _, found := strings.Cut(value, ":")
			return found && plainHeaders[strings.ToLower(strings.TrimSpace(key))]
		case "X", "request":
			return value == "GET"
		case "url":
			get.url = value
			urls++
		case "w", "write-out":
			if program == "curl" {
				format := strings.TrimSpace(strings.ReplaceAll(value, `\n`, ""))
				get.printsStatus = format == "%{http_code}" || format == "%{response_code}"
			}
		}
		return true
	}
	args := words[1:]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-" || !strings.HasPrefix(arg, "-"):
			get.url = arg
			urls++
		case arg == "--":
			return getCommand{}, false
		case strings.HasPrefix(arg, "--"):
			name, value, inline := strings.Cut(arg[2:], "=")
			takes, known := long[name]
			if !known || (inline && !takes) {
				return getCommand{}, false
			}
			if takes {
				if !inline {
					if i++; i >= len(args) {
						return getCommand{}, false
					}
					value = args[i]
				}
				if !setValue(name, value) {
					return getCommand{}, false
				}
			}
		case program == "wget" && (arg == "-nv" || arg == "-nc"):
		default:
			for j := 1; j < len(arg); j++ {
				takes, known := short[arg[j]]
				if !known {
					return getCommand{}, false
				}
				if !takes {
					continue
				}
				value := arg[j+1:]
				if value == "" {
					if i++; i >= len(args) {
						return getCommand{}, false
					}
					value = args[i]
				}
				if !setValue(string(arg[j]), value) {
					return getCommand{}, false
				}
				break
			}
		}
	}
	return get, urls == 1
}
