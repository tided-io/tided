package fetch

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// A fake Chrome: this test binary, started by the code under test in Chrome's place. It answers the
// DevTools protocol for one of standInSites and writes down each address a document was asked for.

const (
	standInSiteEnv = "TIDED_TEST_CHROME_SITE" // which site it shows
	standInLogEnv  = "TIDED_TEST_CHROME_LOG"  // where it writes its arguments and what was asked for
)

// standInPage is what one load of an address brings.
type standInPage struct {
	html     string
	redirect string // the answer is a redirect to this address
	goes     string // where the page sends the frame once it has loaded, "" to stay
	posts    bool   // it goes there by posting a form
	early    bool   // it goes there while it is still being read in: Chrome then reports no load event
	atOnce   bool   // it goes there right after its load event
	asRead   bool   // it goes there when it is read
	makes    string // the page it makes itself when it is read, which takes its place and goes there at once
	silent   bool   // its address does not answer
	dialog   bool   // it opens a dialog, and stands still until it is answered
	lost     bool   // the address brings nothing, and Chrome shows a page of its own that says so
	download bool   // the address brings a file, and Chrome shows nothing

	files   []string      // what it asks for once it has loaded, by Chrome's name for the kind of file
	greedy  bool          // it asks for the last of them again and again, until it is refused
	waitFor string        // what does not come: "parsing", "loading" or "an answer"
	after   time.Duration // the answer does come then, or, when it waits for nothing, its load event
	before  string        // what the page says until that comes
	late    time.Duration // how long its own answer takes
}

const (
	standInAddress = "https://example.invalid/app"
	standInLate    = 400 * time.Millisecond // how long a late answer takes
)

// standInSites say what the nth document asked for brings, from 1.
var standInSites = map[string]func(n int, address string) standInPage{
	"stays": func(int, string) standInPage {
		return standInPage{html: "<html><body><nav>menu</nav><main><h1>JS_HYDRATED_VALUE</h1></main></body></html>"}
	},
	"sets a cookie and loads itself again": func(n int, address string) standInPage {
		if n == 1 {
			return standInPage{html: "<p>wait</p>", goes: address}
		}
		return standInPage{html: "<p>the page</p>"}
	},
	"loads itself again and then posts a form": func(n int, address string) standInPage {
		if n == 3 {
			return standInPage{html: "<p>the page</p>"}
		}
		return standInPage{html: "<p>wait</p>", goes: address, posts: n == 2}
	},
	"loads itself again without end": func(n int, address string) standInPage {
		return standInPage{html: fmt.Sprintf("<p>load %d</p>", n), goes: address}
	},
	"loads itself again as it is read in": func(n int, address string) standInPage {
		return standInPage{html: fmt.Sprintf("<p>load %d</p>", n), goes: address, early: true}
	},
	"goes on to a new address without end": func(n int, _ string) standInPage {
		return standInPage{html: fmt.Sprintf("<p>load %d</p>", n), goes: fmt.Sprintf("%s?%d", standInAddress, n)}
	},
	"posts a form to itself without end": func(n int, address string) standInPage {
		return standInPage{html: fmt.Sprintf("<p>load %d</p>", n), goes: address, posts: true}
	},
	"comes back to itself over a redirect": func(n int, address string) standInPage {
		if address == standInAddress {
			return standInPage{redirect: standInAddress + "/there"}
		}
		return standInPage{html: fmt.Sprintf("<p>load %d</p>", n), goes: standInAddress}
	},
	"is sent back by a redirect after two loads": func(n int, _ string) standInPage {
		switch n {
		case 1:
			return standInPage{html: "<p>wait</p>", goes: standInAddress}
		case 2:
			return standInPage{html: "<p>agree</p>", goes: standInAddress + "/agree"}
		case 3:
			return standInPage{redirect: standInAddress}
		}
		return standInPage{html: "<p>the page</p>"}
	},
	"goes on to an address without a page": func(n int, _ string) standInPage {
		if n == 1 {
			return standInPage{html: "<p>one moment</p>", goes: standInAddress + "/gone"}
		}
		return standInPage{html: "<p>This site cannot be reached</p>", lost: true}
	},
	"goes on as it is read, and then goes on at once": func(n int, _ string) standInPage {
		switch n {
		case 1:
			return standInPage{html: "<p>one moment</p>", goes: standInAddress + "?1"}
		case 2:
			return standInPage{html: "<p>one moment</p>", goes: standInAddress + "?2", late: standInLate, early: true}
		}
		return standInPage{html: "<p>the page</p>", before: "<p>loading</p>", after: 50 * time.Millisecond}
	},
	"goes on as it is read, and never loads all its files": func(n int, _ string) standInPage {
		if n == 1 {
			return standInPage{html: "<p>one moment</p>", goes: standInAddress + "?1", early: true, waitFor: "loading"}
		}
		return standInPage{html: "<p>the page</p>", before: "<p>loading</p>", after: 50 * time.Millisecond, late: standInLate}
	},
	"goes on to an address that does not answer": func(n int, _ string) standInPage {
		return standInPage{html: "<p>the page</p>", goes: standInAddress + "/silent", silent: n == 2}
	},
	"goes on, right after it has loaded, to an address that does not answer": func(n int, _ string) standInPage {
		return standInPage{html: "<p>the page</p>", goes: standInAddress + "/silent", silent: n == 2, atOnce: true}
	},
	"goes on to a page that answers late and loads slowly": func(n int, _ string) standInPage {
		if n == 1 {
			return standInPage{html: "<p>one moment</p>", goes: standInAddress + "?1"}
		}
		return standInPage{html: "<p>the page</p>", before: "<p>loading</p>", late: standInLate, after: 9 * standInLate / 4}
	},
	"answers after the time a page has to load": func(int, string) standInPage {
		return standInPage{html: "<p>the page</p>", late: 4 * standInLate}
	},
	"makes itself anew as it is read": func(int, string) standInPage {
		return standInPage{html: "<p>one moment</p>", makes: "<p>the page</p>"}
	},
	"makes itself anew as it is read, and then goes on at once": func(n int, _ string) standInPage {
		if n == 1 {
			return standInPage{html: "<p>one moment</p>", makes: "<p>wait</p>", goes: standInAddress + "?1"}
		}
		return standInPage{html: "<p>the page</p>"}
	},
	"goes on to a file": func(n int, _ string) standInPage {
		return standInPage{html: "<p>the page</p>", goes: standInAddress + "/file", download: n == 2}
	},
	"goes on because it is read": func(n int, address string) standInPage {
		return standInPage{html: fmt.Sprintf("<p>load %d</p>", n), goes: address, asRead: true}
	},
	"goes on to a page that is never read in to its end": func(n int, _ string) standInPage {
		if n == 1 {
			return standInPage{html: "<p>one moment</p>", goes: standInAddress + "?1"}
		}
		return standInPage{html: "<p>a part</p>", waitFor: "parsing"}
	},
	"is a file to download": func(int, string) standInPage { return standInPage{download: true} },
	"redirects to itself":   func(_ int, address string) standInPage { return standInPage{redirect: address} },
	"opens a dialog":        func(int, string) standInPage { return standInPage{html: "<p>the page</p>", dialog: true} },
	"asks for files": func(int, string) standInPage {
		return standInPage{html: "<p>the page</p>", files: []string{"Script", "Image", "Media", "Font", "Fetch"}}
	},
	"asks for data without end": func(int, string) standInPage {
		return standInPage{html: "<p>the page</p>", files: []string{"XHR"}, greedy: true}
	},
	"is never read in to its end": func(int, string) standInPage { return standInPage{html: "<p>a part</p>", waitFor: "parsing"} },
	"never loads all its files":   func(int, string) standInPage { return standInPage{html: "<p>the page</p>", waitFor: "loading"} },
	"has a live feed":             func(int, string) standInPage { return standInPage{html: "<p>the page</p>", waitFor: "an answer"} },
	"gets its text late": func(int, string) standInPage {
		return standInPage{html: "<p>the page</p>", before: "<p>loading</p>", waitFor: "an answer", after: time.Second}
	},
	"is longer than asked": func(int, string) standInPage { return standInPage{html: strings.Repeat("long ", 20<<10)} },
}

// serveAsChrome is the main function of the fake Chrome.
func serveAsChrome(name string) int {
	log, err := os.OpenFile(os.Getenv(standInLogEnv), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 1
	}
	fmt.Fprintf(log, "args %s\n", strings.Join(os.Args[1:], " "))
	switch name {
	case "cannot start":
		fmt.Fprintln(os.Stderr, "no display")
		return 1
	case "says nothing":
		time.Sleep(time.Minute)
	}
	site, out, commands := standInSites[name], os.NewFile(4, "out"), make(chan []byte)
	go func() {
		defer close(commands)
		for in := bufio.NewReader(os.NewFile(3, "in")); ; {
			text, err := in.ReadBytes(0)
			if err != nil {
				return
			}
			commands <- text
		}
	}()
	say := func(m map[string]any) {
		text, _ := json.Marshal(m)
		_, _ = out.Write(append(text, 0))
	}
	event := func(method string, params any) {
		say(map[string]any{"method": method, "params": params, "sessionId": "session"})
	}
	var (
		n         int              // documents asked for
		now, next standInPage      // the page that is there, and the one that is being answered
		navigate  float64          // the command that is answered when a document is there
		read      float64          // the command to read a page that asks for a document first
		held      string           // the address a document is asked for at, while that is held
		away      bool             // the frame is on its way to that document
		kept      [][]byte         // the commands that wait until it is there
		comes     <-chan time.Time // when what the page waits for comes
	)
	said := func(html string) map[string]any {
		return map[string]any{"result": map[string]any{"type": "string", "value": html}}
	}
	// ask holds a request for a document, as Fetch.enable has it.
	ask := func(address, after string, posts bool) {
		away = true
		method := "GET"
		if posts {
			method = "POST"
		}
		request := map[string]any{"requestId": "document", "frameId": "top", "resourceType": "Document", "request": map[string]any{"url": address, "method": method}}
		if after != "" {
			request["redirectedRequestId"] = after
		}
		event("Fetch.requestPaused", request)
	}
	// load has the page that is there ask for the first of its files, or go where it goes.
	load := func() {
		switch {
		case len(now.files) > 0:
			event("Fetch.requestPaused", map[string]any{"requestId": "file", "frameId": "top", "resourceType": now.files[0], "request": map[string]any{"url": standInAddress + "/file", "method": "GET"}})
		case now.waitFor == "an answer":
			if now.after > 0 {
				comes = time.After(now.after)
			}
		case now.goes == "" || now.asRead || now.makes != "":
			event("Emulation.virtualTimeBudgetExpired", map[string]any{})
		default:
			held = now.goes
			ask(held, "", now.posts)
		}
	}
	// show puts the document that was answered in the frame.
	show := func() {
		now, comes, away = next, nil, false
		frame := map[string]any{"id": "top", "url": held}
		if now.lost {
			frame = map[string]any{"id": "top", "url": "chrome-error://chromewebdata/", "unreachableUrl": held}
		}
		event("Page.frameNavigated", map[string]any{"frame": frame})
		event("Page.frameStoppedLoading", map[string]any{"frameId": "a frame in it"})
		if navigate != 0 {
			say(map[string]any{"id": navigate, "result": map[string]any{"frameId": "top"}, "sessionId": "session"})
			navigate = 0
		}
		if now.dialog {
			event("Page.javascriptDialogOpening", map[string]any{"message": "hello"})
			return
		}
		if now.waitFor != "parsing" && (!now.early || now.waitFor == "loading") {
			event("Page.domContentEventFired", map[string]any{})
		}
		switch {
		case now.early:
			held = now.goes
			ask(held, "", false)
		case now.waitFor == "parsing" || now.waitFor == "loading":
		case now.after > 0 && now.waitFor == "":
			comes = time.After(now.after)
		default:
			event("Page.loadEventFired", map[string]any{})
			if now.atOnce {
				held = now.goes
				ask(held, "", false)
			}
		}
	}
	for {
		var text []byte
		if !away && len(kept) > 0 {
			text, kept = kept[0], kept[1:]
		} else {
			select {
			case <-comes:
				if away {
					show()
					continue
				}
				comes, now.before = nil, ""
				if now.waitFor == "an answer" {
					event("Emulation.virtualTimeBudgetExpired", map[string]any{})
				} else {
					event("Page.loadEventFired", map[string]any{})
				}
				continue
			case text = <-commands:
				if text == nil {
					return 0
				}
			}
		}
		var c struct {
			ID     float64        `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(text[:len(text)-1], &c); err != nil {
			return 1
		}
		answer := func(result any) { say(map[string]any{"id": c.ID, "result": result, "sessionId": "session"}) }
		switch c.Method {
		case "Emulation.setVirtualTimePolicy", "Runtime.evaluate", "Page.captureScreenshot":
			if away {
				fmt.Fprintf(log, "kept %s\n", c.Method)
				kept = append(kept, text)
				continue
			}
		}
		switch c.Method {
		case "Browser.setDownloadBehavior":
			answer(map[string]any{})
			fmt.Fprintf(log, "downloads: %s\n", c.Params["behavior"])
		case "Target.createTarget":
			answer(map[string]any{"targetId": "top"})
		case "Target.attachToTarget":
			answer(map[string]any{"sessionId": "session"})
		case "Page.getFrameTree":
			answer(map[string]any{"frameTree": map[string]any{"frame": map[string]any{"id": "top"}}})
		case "Fetch.enable":
			answer(map[string]any{})
			for _, p := range c.Params["patterns"].([]any) {
				// Without a kind, a pattern holds every kind of request.
				if kind, ok := p.(map[string]any)["resourceType"]; !ok || kind == "" {
					fmt.Fprintln(log, "holds everything")
				}
			}
		case "Page.navigate":
			navigate, held = c.ID, c.Params["url"].(string)
			ask(held, "", false)
		case "Fetch.continueRequest":
			answer(map[string]any{})
			if c.Params["requestId"] == "file" {
				fmt.Fprintf(log, "file %s\n", now.files[0])
				if !now.greedy {
					now.files = now.files[1:]
				}
				load()
				continue
			}
			n++
			fmt.Fprintf(log, "asked %s\n", held)
			next = site(n, held)
			if next.redirect != "" {
				held = next.redirect
				ask(held, "document", false)
				continue
			}
			if next.download {
				away = false
				if navigate == 0 {
					now.goes = ""
					event("Page.frameStoppedLoading", map[string]any{"frameId": "top"})
					continue
				}
				say(map[string]any{"id": navigate, "result": map[string]any{"frameId": "top", "errorText": "net::ERR_ABORTED", "isDownload": true}, "sessionId": "session"})
				continue
			}
			switch {
			case next.silent:
			case next.late > 0:
				comes = time.After(next.late)
			default:
				show()
			}
			if read != 0 {
				say(map[string]any{"id": read, "result": said(now.html), "sessionId": "session"})
				read = 0
			}
		case "Fetch.failRequest":
			answer(map[string]any{})
			if c.Params["requestId"] == "file" {
				fmt.Fprintf(log, "no %s %s\n", now.files[0], c.Params["errorReason"])
				now.files = now.files[1:]
				load()
				continue
			}
			fmt.Fprintf(log, "refused %s %s\n", held, c.Params["errorReason"])
			away = false
			switch {
			case navigate != 0:
				say(map[string]any{"id": navigate, "result": map[string]any{"frameId": "top", "errorText": "net::ERR_ABORTED"}, "sessionId": "session"})
			case read != 0:
				say(map[string]any{"id": read, "result": said(now.html), "sessionId": "session"})
				read = 0
			default:
				event("Page.frameStoppedLoading", map[string]any{"frameId": "top"})
				now.goes = ""
				if !now.early {
					event("Emulation.virtualTimeBudgetExpired", map[string]any{})
				}
			}
		case "Page.stopLoading":
			if navigate != 0 {
				say(map[string]any{"id": navigate, "result": map[string]any{"frameId": "top", "errorText": "net::ERR_ABORTED"}, "sessionId": "session"})
				navigate = 0
			}
			away, comes, now.goes = false, nil, ""
			event("Page.frameStoppedLoading", map[string]any{"frameId": "top"})
			answer(map[string]any{})
		case "Page.handleJavaScriptDialog":
			answer(map[string]any{})
			event("Page.loadEventFired", map[string]any{})
		case "Emulation.setVirtualTimePolicy":
			answer(map[string]any{})
			load()
		case "Runtime.evaluate":
			switch {
			case now.makes != "":
				before := now.html
				next = standInPage{html: now.makes, goes: now.goes, early: now.goes != ""}
				show()
				answer(said(before))
			case now.asRead:
				read, held = c.ID, now.goes
				ask(held, "", false)
			case now.before != "":
				answer(said(now.before))
			default:
				answer(said(now.html))
			}
		case "Page.captureScreenshot":
			answer(map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("picture of " + now.html))})
		case "Browser.close":
			return 0
		default:
			answer(map[string]any{})
		}
	}
}

// standInChrome has the code under test start the fake Chrome for a site, and returns a client and
// what the fake wrote down so far.
func standInChrome(t *testing.T, site string) (*Client, func() []string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake Chrome reads its pipes by number")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("TIDED_BROWSER", self)
	t.Setenv(standInSiteEnv, site)
	t.Setenv(standInLogEnv, log)
	// Under the race detector a program waits a second before it exits.
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	c, _, _ := newTestClient(func(*http.Request) (*http.Response, error) {
		return textResponse(http.StatusNotFound, "text/plain", ""), nil
	})
	return c, func() []string {
		written, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(written)), "\n")
	}
}

// Chrome follows a page wherever it sends the reader, itself included, for as long as it is open:
// one read of a page that reloads itself came to thousands of requests.
func TestBuiltInBrowserFollowsAPageAFewTimes(t *testing.T) {
	const a = standInAddress
	for _, tc := range []struct {
		site    string
		asked   []string
		refused string // the address that is not asked for again
		html    string // the page that is read
		hurry   bool
		kept    string // the command that comes while the page is on its way to another one
	}{
		{site: "stays", asked: []string{a}, html: "<html><body><nav>menu</nav><main><h1>JS_HYDRATED_VALUE</h1></main></body></html>"},
		{site: "sets a cookie and loads itself again", asked: []string{a, a}, html: "<p>the page</p>"},
		{site: "loads itself again and then posts a form", asked: []string{a, a, a}, html: "<p>the page</p>"},
		{site: "loads itself again without end", asked: []string{a, a}, refused: a, html: "<p>load 2</p>"},
		{site: "loads itself again as it is read in", asked: []string{a, a}, refused: a, html: "<p>load 2</p>"},
		{site: "goes on to a new address without end", asked: []string{a, a + "?1", a + "?2", a + "?3", a + "?4", a + "?5"}, refused: a + "?6", html: "<p>load 6</p>"},
		{site: "posts a form to itself without end", asked: []string{a, a, a, a, a, a}, refused: a, html: "<p>load 6</p>"},
		{site: "comes back to itself over a redirect", asked: []string{a, a + "/there", a, a + "/there"}, refused: a, html: "<p>load 4</p>"},
		{site: "is sent back by a redirect after two loads", asked: []string{a, a, a + "/agree", a}, html: "<p>the page</p>"},
		{site: "opens a dialog", asked: []string{a}, html: "<p>the page</p>"},
		// What it asked for before it was read is still followed, and what it asks for then is not.
		{site: "goes on as it is read, and then goes on at once", asked: []string{a, a + "?1", a + "?2"}, html: "<p>the page</p>", hurry: true},
		{site: "goes on as it is read, and never loads all its files", asked: []string{a, a + "?1"}, html: "<p>the page</p>", hurry: true},
		{site: "makes itself anew as it is read", asked: []string{a}, html: "<p>the page</p>"},
		{site: "makes itself anew as it is read, and then goes on at once", asked: []string{a, a + "?1"}, html: "<p>the page</p>"},
		{site: "goes on to a file", asked: []string{a, a + "/file"}, html: "<p>the page</p>"},
		{site: "goes on to an address that does not answer", asked: []string{a, a + "/silent"}, html: "<p>the page</p>", hurry: true},
		{site: "goes on, right after it has loaded, to an address that does not answer", asked: []string{a, a + "/silent"}, html: "<p>the page</p>", hurry: true, kept: "Emulation.setVirtualTimePolicy"},
		{site: "goes on to a page that answers late and loads slowly", asked: []string{a, a + "?1"}, html: "<p>the page</p>", hurry: true},
		{site: "answers after the time a page has to load", asked: []string{a}, html: "<p>the page</p>", hurry: true},
		{site: "goes on because it is read", asked: []string{a}, refused: a, html: "<p>load 1</p>"},
	} {
		t.Run(tc.site, func(t *testing.T) {
			c, log := standInChrome(t, tc.site)
			if tc.hurry {
				hurry(t)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			started := time.Now()
			html, _, _, err := c.FetchRendered(ctx, a, 64<<10, "")
			if err != nil {
				t.Fatal(err)
			}
			if string(html) != tc.html {
				t.Errorf("the page read is %q, want %q", html, tc.html)
			}
			if took := time.Since(started); took > 10*time.Second {
				t.Errorf("the page was read after %v", took)
			}
			var asked, refused, kept []string
			lines := log()
			if !slices.Contains(lines, "holds everything") {
				t.Error("Chrome is not told to hold what the page asks for")
			}
			if !slices.Contains(lines, "downloads: deny") {
				t.Error("Chrome is not told to keep no file a page sends")
			}
			for _, line := range lines {
				if address, ok := strings.CutPrefix(line, "asked "); ok {
					asked = append(asked, address)
				}
				if address, ok := strings.CutPrefix(line, "refused "); ok {
					refused = append(refused, address)
				}
				if command, ok := strings.CutPrefix(line, "kept "); ok {
					kept = append(kept, command)
				}
			}
			if !reflect.DeepEqual(asked, tc.asked) {
				t.Errorf("asked the site for %q, want %q", asked, tc.asked)
			}
			// Chrome shows an error page in the page's place for every reason but this one.
			var want []string
			if tc.refused != "" {
				want = []string{tc.refused + " Aborted"}
			}
			if !reflect.DeepEqual(refused, want) {
				t.Errorf("refused %q, want %q", refused, want)
			}
			// Each of these costs the fetch the time an address has to answer.
			if got := strings.Join(kept, ", "); got != tc.kept {
				t.Errorf("Chrome was asked about a page on its way to another one: %q, want %q", got, tc.kept)
			}
		})
	}
}

func TestBuiltInBrowserSaysWhyItReadNoPage(t *testing.T) {
	for _, tc := range []struct {
		site, class, reason, says string
	}{
		{"redirects to itself", OutcomeFailedPermanent, ReasonRedirectRefused, "redirect limit reached"},
		{"is longer than asked", OutcomeFailedConfig, ReasonTooLarge, "exceeds bytes_per_fetch limit (65536 bytes)"},
		{"goes on to an address without a page", OutcomeFailedRetryable, ReasonRenderFailed, standInAddress + "/gone brought no page"},
		{"is a file to download", OutcomeFailedRetryable, ReasonRenderFailed, "the address is a download"},
		{"cannot start", OutcomeFailedRetryable, ReasonRenderFailed, "no display"},
		{"says nothing", OutcomeFailedRetryable, ReasonTimeout, "the page was not ready in time"},
		{"is never read in to its end", OutcomeFailedRetryable, ReasonTimeout, "the page was not ready in time"},
		{"goes on to a page that is never read in to its end", OutcomeFailedRetryable, ReasonTimeout, "the page was not ready in time"},
	} {
		t.Run(tc.site, func(t *testing.T) {
			c, _ := standInChrome(t, tc.site)
			if strings.HasSuffix(tc.site, "is never read in to its end") {
				hurry(t)
			}
			ctx := context.Background()
			if tc.site == "says nothing" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 500*time.Millisecond)
				defer cancel()
			}
			_, _, _, err := c.FetchRendered(ctx, standInAddress, 64<<10, "")
			var typed *FetchError
			if !errors.As(err, &typed) || typed.Class != tc.class || typed.Reason != tc.reason || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("got %v (%+v), want %s, %s, and %q in the text", err, typed, tc.class, tc.reason, tc.says)
			}
		})
	}
}

// A file that is there and cannot be run is no browser. A second try would not make it one.
func TestBuiltInBrowserThatCannotBeStarted(t *testing.T) {
	c, _ := standInChrome(t, "stays")
	bin := filepath.Join(t.TempDir(), "chrome")
	if err := os.WriteFile(bin, []byte("\x00not a program\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, _, err := c.FetchRendered(context.Background(), standInAddress, 64<<10, bin)
	if class, reason, _, _ := ClassifyError(err); class != OutcomeFailedConfig || reason != ReasonNoBrowser {
		t.Errorf("%s %s (%v), want %s %s", class, reason, err, OutcomeFailedConfig, ReasonNoBrowser)
	}
}

// hurry has a test wait a moment where a fetch waits for seconds. A late answer comes when the time
// a page is held for is over, and before the time to load is.
func hurry(t *testing.T) {
	load, hold := chromeLoadTime, chromeHoldTime
	t.Cleanup(func() { chromeLoadTime, chromeHoldTime = load, hold })
	chromeLoadTime, chromeHoldTime = 3*standInLate, standInLate/2
}

// A tracker that does not answer holds a page's load event back, and a live feed always has more to
// come. Neither page used to be read at all: the fetch waited until its time was over. A wait that is
// longer than the time for such answers takes its place.
func TestBuiltInBrowserReadsAPageThatIsWaitingForMore(t *testing.T) {
	for _, tc := range []struct {
		site   string
		waitMS int
		html   string
	}{
		{"never loads all its files", 50, "<p>the page</p>"},
		{"has a live feed", 50, "<p>the page</p>"},
		{"gets its text late", 50, "<p>loading</p>"},
		{"gets its text late", 10000, "<p>the page</p>"},
	} {
		hurry(t)
		c, _ := standInChrome(t, tc.site)
		html, _, _, err := c.FetchRenderedWithWait(context.Background(), standInAddress, 64<<10, "", tc.waitMS)
		if err != nil || string(html) != tc.html {
			t.Errorf("a page that %s, with a wait of %d ms: read %q, %v, want %q", tc.site, tc.waitMS, html, err, tc.html)
		}
	}
}

// However long a page is waited for, there is time left to read it. Where a fetch has little time,
// the page still gets the most of it.
func TestBuiltInBrowserReadsAPageBeforeTheTimeIsOver(t *testing.T) {
	for left, want := range map[time.Duration]time.Duration{50 * time.Second: 47 * time.Second, 4 * time.Second: 3 * time.Second} {
		b := &chrome{end: time.Now().Add(left)}
		if got := b.within(time.Minute); got > want || got < want-time.Second/2 {
			t.Errorf("with %v left a page is waited for %v, want %v", left, got, want)
		}
	}
	for _, site := range []string{
		"never loads all its files", "has a live feed", "gets its text late",
		"goes on, right after it has loaded, to an address that does not answer",
	} {
		c, _ := standInChrome(t, site)
		ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
		html, _, _, err := c.FetchRendered(ctx, standInAddress, 64<<10, "")
		cancel()
		if err != nil || string(html) != "<p>the page</p>" {
			t.Errorf("a page that %s: read %q, %v", site, html, err)
		}
	}
}

// A reader of the text needs no images, films and fonts, and each is one more request to the site.
func TestBuiltInBrowserLoadsPicturesOnlyForAPicture(t *testing.T) {
	const off = "--blink-settings=imagesEnabled=false"
	files := func(lines []string) (got []string) {
		for _, line := range lines {
			if strings.HasPrefix(line, "file ") || strings.HasPrefix(line, "no ") {
				got = append(got, line)
			}
		}
		return got
	}
	c, log := standInChrome(t, "asks for files")
	if _, _, _, err := c.FetchRendered(context.Background(), standInAddress, 64<<10, ""); err != nil {
		t.Fatal(err)
	}
	want := []string{"file Script", "no Image BlockedByClient", "no Media BlockedByClient", "no Font BlockedByClient", "file Fetch"}
	if got := files(log()); !reflect.DeepEqual(got, want) {
		t.Errorf("for the text: %q, want %q", got, want)
	}
	if !strings.Contains(log()[0], off) {
		t.Errorf("for the text Chrome is started without %s: %q", off, log()[0])
	}

	c, log = standInChrome(t, "asks for files")
	if _, _, err := c.FetchScreenshot(context.Background(), standInAddress, 64<<10, "", 0, ""); err != nil {
		t.Fatal(err)
	}
	want = []string{"file Script", "file Image", "file Media", "file Font", "file Fetch"}
	if got := files(log()); !reflect.DeepEqual(got, want) {
		t.Errorf("for a picture: %q, want %q", got, want)
	}
	if strings.Contains(log()[0], off) {
		t.Errorf("for a picture Chrome is started without images: %q", log()[0])
	}
}

// A page's script can ask for data again as soon as it has some, for as long as its page is open.
func TestBuiltInBrowserAsksForSoManyThingsAndNoMore(t *testing.T) {
	c, log := standInChrome(t, "asks for data without end")
	html, _, _, err := c.FetchRendered(context.Background(), standInAddress, 64<<10, "")
	if err != nil || string(html) != "<p>the page</p>" {
		t.Errorf("read %q, %v", html, err)
	}
	asked := 0
	for _, line := range log() {
		if strings.HasPrefix(line, "asked ") || strings.HasPrefix(line, "file ") {
			asked++
		}
	}
	if asked != maxRequests {
		t.Errorf("asked for %d things, want %d", asked, maxRequests)
	}
}

// A page can be longer than what a fetch may keep. It is not read to its end first.
func TestBuiltInBrowserStopsReadingAnAnswerThatIsTooLong(t *testing.T) {
	const long, short = `{"id":1,"result":{}}` + "\x00", `{"id":2}` + "\x00"
	b := newChrome(nil, io.NopCloser(strings.NewReader(short+long)), len(short))
	if m, err := b.next(); err != nil || m.ID != 2 {
		t.Fatalf("the short answer: %+v, %v", m, err)
	}
	if _, err := b.next(); !errors.Is(err, errMessageTooLong) {
		t.Errorf("the long answer: %v, want %v", err, errMessageTooLong)
	}
}

// A frame in the page is held to the same count, and its loads are no loads of the page.
func TestEachFrameOfAPageIsCountedByItself(t *testing.T) {
	b := newChrome(nil, nil, 0)
	const widget = "https://example.invalid/widget"
	var let []bool
	for range 3 {
		let = append(let, b.visits("widget").follows(widget, false, false))
		b.visits("widget").arrived()
	}
	if want := []bool{true, true, false}; !reflect.DeepEqual(let, want) {
		t.Errorf("loads of a frame that were followed: %v, want %v", let, want)
	}
	if !b.visits("top").follows(widget, false, false) {
		t.Error("the page may not go to an address because a frame in it loaded that")
	}
}
