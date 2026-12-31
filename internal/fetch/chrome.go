package fetch

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/netguard"
)

const (
	// maxAddressLoads is how often one fetch loads one address in the built-in browser. A page that
	// sets a cookie and loads itself again needs the second load. One that asks for a third would go
	// on asking: it stays on the document it shows, and that is read. What a redirect leads to and a
	// form that is posted are held to maxRedirects alone.
	maxAddressLoads = 2
	// maxRequests is how many things one fetch asks for in the built-in browser, the page and all its
	// files together. A script can ask again and again for as long as its page is open.
	maxRequests = 500
	// chromeQuitTime is how long Chrome may take to exit when it is told to.
	chromeQuitTime = 3 * time.Second
)

// How long the built-in browser waits for a page. Variables, so that the tests need not wait.
var (
	// chromeLoadTime is how long a page may take to load. One file that never comes holds its load
	// event back for good, so a page that is parsed by then is read without it. An address the page
	// goes on to has as long to answer.
	chromeLoadTime = 30 * time.Second
	// chromeHoldTime is how long a loaded page is waited for while answers are on their way to it,
	// unless its render_wait is longer. A live feed or a chat box always has one on its way.
	chromeHoldTime = 10 * time.Second
	// chromeReadTime is what is kept back of a fetch's time for reading the page, whatever is still
	// waited for then. Where little time is left it is a quarter of that.
	chromeReadTime = 3 * time.Second
)

// chrome is a Chrome that was started for one fetch, with the page it holds. TIDED speaks the
// DevTools protocol to it over two pipes, which no other process on the machine can reach: one JSON
// text after another, each ended by a zero byte. It takes the steps Chrome's own --dump-dom and
// --screenshot take, and one they do not: each request of the page is held until it is counted.
type chrome struct {
	cmd      *exec.Cmd
	stderr   *limitedBuffer
	to       io.WriteCloser
	from     io.ReadCloser
	in       *bufio.Reader        // reads from
	longest  int                  // bytes in the longest message that is read
	says     chan devtoolsMessage // what Chrome says; closed when no more of it is read
	ended    error                // why that is so
	calls    int                  // the id of the last command
	end      time.Time            // when the time for the fetch is over, if it ever is
	session  string               // the page's session; empty for a command to the browser itself
	textOnly bool                 // the page is read for its text, without images, media and fonts

	asked     int                     // how many things the page has asked the web for
	top       string                  // the id of the page's top frame
	frames    map[string]*frameVisits // by frame id
	documents int                     // how many documents the top frame has shown
	moving    bool                    // it is on its way to another one
	parsed    bool                    // the last of them is read in to its end
	loaded    bool                    // it fired its load event
	waited    bool                    // the time given to it has passed
	strayed   bool                    // a move of the top frame was not followed
	lost      string                  // the address that brought no page, while Chrome shows one of its own
}

// frameVisits is what one frame has asked the site for.
type frameVisits struct {
	asked int            // documents, those a redirect led to included
	under []string       // the addresses of the load that is under way: its own and its redirects'
	loads map[string]int // how often an address brought the frame a document
}

// devtoolsMessage is a command, its answer or an event.
type devtoolsMessage struct {
	ID      int             `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Session string          `json:"sessionId,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

var (
	errChromeGone     = errors.New("the browser ended before the page was read")
	errMessageTooLong = errors.New("exceeds bytes_per_fetch limit")
	errPageLate       = errors.New("the page was not ready in time")
)

// chromeProfile is what the profile of a fetch starts with. A page can name addresses to be loaded
// ahead of a visit, and Chrome asks for them outside the page, where nothing is counted. With this
// it asks for none.
const chromeProfile = `{"net":{"network_prediction_options":2}}`

// chromeCommand starts Chrome for one fetch: headless, under TIDED's User-Agent, in a profile that
// is new and is removed afterwards. Chrome brings a new profile up to date when it starts, its
// components, its extensions and its list of trials. Two switches stop that, so that a fetch does
// not ask for Chrome's own updates each time. Two more give it a stand-in for the key it keeps in
// the keychain or keyring of the person who runs it: a profile that is thrown away holds no password.
// A page that is gone back to is loaded again, so that its request is counted like any other. And a
// page gets no windows: Chrome blocks those that nobody clicked for, and its headless shell needs to
// be told.
func chromeCommand(ctx context.Context, bin, profileDir string, more ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, append([]string{
		"--headless",
		"--disable-gpu",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-component-update",
		"--disable-back-forward-cache",
		"--block-new-web-contents",
		"--use-mock-keychain",
		"--password-store=basic",
		"--user-data-dir=" + profileDir,
		"--user-agent=" + UserAgent,
		"--remote-debugging-pipe",
	}, more...)...)
	netguard.ConfigureSubprocess(cmd)
	return cmd
}

// startChrome starts Chrome in profileDir. It is killed when ctx ends.
func startChrome(ctx context.Context, bin, profileDir string, longest int, more ...string) (*chrome, error) {
	if err := os.Mkdir(filepath.Join(profileDir, "Default"), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(profileDir, "Default", "Preferences"), []byte(chromeProfile), 0o600); err != nil {
		return nil, err
	}
	chromeReads, to, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	from, chromeWrites, err := os.Pipe()
	if err != nil {
		_, _ = chromeReads.Close(), to.Close()
		return nil, err
	}
	b := newChrome(to, from, longest)
	b.end, _ = ctx.Deadline()
	b.cmd = chromeCommand(ctx, bin, profileDir, more...)
	b.stderr = &limitedBuffer{max: 4 << 10}
	b.cmd.Stderr = b.stderr
	if err = handPipes(b.cmd, chromeReads, chromeWrites); err == nil {
		if err = b.cmd.Start(); err != nil {
			err = startError{err}
		}
	}
	// Chrome has its own ends now. Held here, they would hide that it has gone.
	_, _ = chromeReads.Close(), chromeWrites.Close()
	if err != nil {
		_, _ = to.Close(), from.Close()
		return nil, err
	}
	go b.listen()
	return b, nil
}

func newChrome(to io.WriteCloser, from io.ReadCloser, longest int) *chrome {
	return &chrome{
		to: to, from: from, in: bufio.NewReaderSize(from, 64<<10), longest: longest,
		says: make(chan devtoolsMessage), frames: map[string]*frameVisits{},
	}
}

// listen hands on what Chrome says until it says no more.
func (b *chrome) listen() {
	defer close(b.says)
	for {
		m, err := b.next()
		if err != nil {
			b.ended = err
			return
		}
		b.says <- m
	}
}

// quit ends Chrome, with kill when it does not exit by itself, and returns what it wrote on stderr.
func (b *chrome) quit(kill func()) string {
	_, _ = b.send("Browser.close", nil)
	_ = b.to.Close()
	// Chrome does not exit while it has something to say and nobody reads.
	go func() {
		for range b.says {
		}
		_, _ = io.Copy(io.Discard, b.from)
	}()
	late := time.AfterFunc(chromeQuitTime, kill)
	defer late.Stop()
	_ = b.cmd.Wait()
	_ = b.from.Close()
	return strings.TrimSpace(b.stderr.String())
}

// send gives Chrome a command and returns its id. It does not wait for the answer.
func (b *chrome) send(method string, params any) (int, error) {
	b.calls++
	command := map[string]any{"id": b.calls, "method": method}
	if params != nil {
		command["params"] = params
	}
	if b.session != "" {
		command["sessionId"] = b.session
	}
	text, err := json.Marshal(command)
	if err != nil {
		return 0, err
	}
	if _, err := b.to.Write(append(text, 0)); err != nil {
		return 0, errChromeGone
	}
	return b.calls, nil
}

// next reads one message.
func (b *chrome) next() (devtoolsMessage, error) {
	var m devtoolsMessage
	var text []byte
	for {
		part, err := b.in.ReadSlice(0)
		if len(text)+len(part) > b.longest {
			return m, errMessageTooLong
		}
		text = append(text, part...)
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return m, errChromeGone
		}
	}
	if err := json.Unmarshal(text[:len(text)-1], &m); err != nil {
		return m, fmt.Errorf("the browser's answer cannot be read: %w", err)
	}
	return m, nil
}

// call gives Chrome a command and waits for the answer. What happens on the page meanwhile is
// attended to. Chrome gives no answer while the page is on its way to another one, so that way ends
// after chromeLoadTime.
func (b *chrome) call(method string, params, result any) error {
	id, err := b.send(method, params)
	if err != nil {
		return err
	}
	late := time.NewTimer(b.within(chromeLoadTime))
	defer late.Stop()
	for {
		select {
		case m, more := <-b.says:
			switch {
			case !more:
				return b.ended
			case m.ID != id:
				if err := b.event(m); err != nil {
					return err
				}
			case m.Error != nil:
				return fmt.Errorf("%s: %s", method, m.Error.Message)
			case result == nil:
				return nil
			default:
				return json.Unmarshal(m.Result, result)
			}
		case <-late.C:
			if b.moving && b.documents > 0 { // the first one is waited for
				if err := b.stay(); err != nil {
					return err
				}
			}
		}
	}
}

// stay has a page that is on its way to another one stay where it is.
func (b *chrome) stay() error {
	b.moving = false
	_, err := b.send("Page.stopLoading", nil)
	return err
}

// within cuts a wait short so that there is time left to read the page.
func (b *chrome) within(limit time.Duration) time.Duration {
	if b.end.IsZero() {
		return limit
	}
	left := time.Until(b.end)
	return min(limit, left-min(chromeReadTime, left/4))
}

// until attends to the page until done says so. It is errPageLate when that takes longer than limit.
func (b *chrome) until(limit time.Duration, done func() bool) error {
	late := time.NewTimer(b.within(limit))
	defer late.Stop()
	for !done() {
		select {
		case m, more := <-b.says:
			if !more {
				return b.ended
			}
			if err := b.event(m); err != nil {
				return err
			}
		case <-late.C:
			return errPageLate
		}
	}
	return nil
}

func (b *chrome) event(m devtoolsMessage) error {
	if m.Method == "" || m.Session != b.session {
		return nil
	}
	switch m.Method {
	case "Fetch.requestPaused":
		return b.request(m.Params)
	case "Page.frameNavigated":
		var p struct {
			Frame struct {
				ID          string `json:"id"`
				Unreachable string `json:"unreachableUrl"`
			} `json:"frame"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			return err
		}
		b.visits(p.Frame.ID).arrived()
		if p.Frame.ID == b.top {
			b.documents++
			b.parsed, b.loaded, b.waited, b.moving = false, false, false, false
			b.lost = p.Frame.Unreachable
		}
	case "Page.domContentEventFired":
		b.parsed = true
	case "Page.loadEventFired":
		b.loaded = true
	case "Page.frameStoppedLoading":
		// A page that loads itself again while it is still being read in gets no load event when
		// that is not followed: Chrome reads no more of it, and says only this.
		var p struct {
			Frame string `json:"frameId"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			return err
		}
		if p.Frame == b.top {
			b.loaded, b.moving = true, false
		}
	case "Emulation.virtualTimeBudgetExpired":
		b.waited = true
	case "Page.javascriptDialogOpening":
		// The page stands still until its question is answered.
		_, err := b.send("Page.handleJavaScriptDialog", map[string]any{"accept": false})
		return err
	case "Inspector.targetCrashed", "Inspector.detached":
		return errors.New("the page crashed or closed itself")
	}
	return nil
}

func (b *chrome) visits(frame string) *frameVisits {
	v := b.frames[frame]
	if v == nil {
		v = &frameVisits{loads: map[string]int{}}
		b.frames[frame] = v
	}
	return v
}

// arrived records that the load under way brought the frame its document.
func (v *frameVisits) arrived() {
	seen := map[string]bool{}
	for _, address := range v.under {
		if !seen[address] {
			seen[address] = true
			v.loads[address]++
		}
	}
	v.under = nil
}

// follows reports whether a frame may ask for a document, and counts it when it may. A frame gets
// the hops the HTTP fetch gets, its redirects, reloads and moves together, and loads no address
// more often than maxAddressLoads. A form that is posted is a new question to the same address.
func (v *frameVisits) follows(address string, redirect, posts bool) bool {
	if v.asked > maxRedirects || !redirect && !posts && v.loads[address] >= maxAddressLoads {
		return false
	}
	v.asked++
	if !redirect {
		v.under = nil
	}
	if !posts {
		v.under = append(v.under, address)
	}
	return true
}

// request answers a request that Chrome holds: it goes on, or it is refused.
func (b *chrome) request(params json.RawMessage) error {
	var p struct {
		RequestID string `json:"requestId"`
		Redirects string `json:"redirectedRequestId"`
		Frame     string `json:"frameId"`
		Type      string `json:"resourceType"`
		Request   struct {
			URL    string `json:"url"`
			Method string `json:"method"`
		} `json:"request"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return err
	}
	refused := ""
	switch p.Type {
	case "Document":
		top := p.Frame == b.top
		// While the page is read it stays where it is.
		if top && b.waited || b.asked >= maxRequests || !b.visits(p.Frame).follows(p.Request.URL, p.Redirects != "", p.Request.Method == "POST") {
			// The frame stays on the document it shows. Every other reason puts an error page there.
			refused = "Aborted"
			b.strayed = b.strayed || top
		} else if top {
			b.moving = true
		}
	case "Image", "Media", "Font":
		if b.textOnly || b.asked >= maxRequests {
			refused = "BlockedByClient"
		}
	default:
		if b.asked >= maxRequests {
			refused = "BlockedByClient"
		}
	}
	if refused != "" {
		_, err := b.send("Fetch.failRequest", map[string]any{"requestId": p.RequestID, "errorReason": refused})
		return err
	}
	b.asked++
	_, err := b.send("Fetch.continueRequest", map[string]any{"requestId": p.RequestID})
	return err
}

// open loads an address in a page of its own.
func (b *chrome) open(address string) error {
	_ = b.call("Browser.setDownloadBehavior", map[string]any{"behavior": "deny"}, nil)
	var target struct {
		ID string `json:"targetId"`
	}
	if err := b.call("Target.createTarget", map[string]any{"url": "about:blank"}, &target); err != nil {
		return err
	}
	var attached struct {
		Session string `json:"sessionId"`
	}
	if err := b.call("Target.attachToTarget", map[string]any{"targetId": target.ID, "flatten": true}, &attached); err != nil {
		return err
	}
	b.session = attached.Session
	if err := b.call("Page.enable", nil, nil); err != nil {
		return err
	}
	var tree struct {
		Tree struct {
			Frame struct {
				ID string `json:"id"`
			} `json:"frame"`
		} `json:"frameTree"`
	}
	if err := b.call("Page.getFrameTree", nil, &tree); err != nil {
		return err
	}
	b.top = tree.Tree.Frame.ID
	everything := []map[string]any{{"urlPattern": "*", "requestStage": "Request"}}
	if err := b.call("Fetch.enable", map[string]any{"patterns": everything}, nil); err != nil {
		return err
	}
	var went struct {
		Error    string `json:"errorText"`
		Download bool   `json:"isDownload"`
	}
	if err := b.call("Page.navigate", map[string]any{"url": address}, &went); err != nil {
		return err
	}
	switch {
	case b.strayed && went.Error != "":
		return failed(OutcomeFailedPermanent, ReasonRedirectRefused, 0, fmt.Errorf("%s: redirect limit reached", address))
	case went.Download:
		return errors.New("the address is a download")
	case went.Error != "":
		return errors.New(went.Error)
	}
	return nil
}

// settled runs read on the page as --dump-dom does: after its load event and waitMS of its own
// time, which stands still while the page waits for an answer. A page that has moved on by then, or
// is on its way, is waited for anew. --dump-dom waits for each answer however long it takes; here a
// page is read as it stands when chromeLoadTime or chromeHoldTime is over, or the time for the fetch
// nearly is.
//
// Where a page sent its frame to an address that brings no page, Chrome shows one of its own that
// says so. That is not the site's, and read is not run on it.
func (b *chrome) settled(waitMS int, read func() error) error {
	hold := max(chromeHoldTime, time.Duration(waitMS)*time.Millisecond)
	look := read
	read = func() error {
		if b.lost != "" {
			return fmt.Errorf("%s brought no page", b.lost)
		}
		return look()
	}
	for {
		shown := b.documents
		late := b.until(chromeLoadTime, func() bool { return b.documents != shown || b.loaded && !b.moving })
		if b.documents != shown {
			continue // the next page has a time of its own
		}
		if late != nil && (!b.parsed || !errors.Is(late, errPageLate)) {
			return late
		}
		if b.moving {
			if err := b.stay(); err != nil {
				return err
			}
		}
		if late == nil { // else its own time went by as well
			if err := b.call("Emulation.setVirtualTimePolicy", map[string]any{
				"policy":                            "pauseIfNetworkFetchesPending",
				"budget":                            waitMS,
				"maxVirtualTimeTaskStarvationCount": 9999,
			}, nil); err != nil {
				return err
			}
			if b.documents == shown {
				b.waited = false // the word on an earlier document can still have been on its way
				err := b.until(hold, func() bool { return b.waited || b.moving || b.documents != shown })
				if err != nil && !errors.Is(err, errPageLate) {
					return err
				}
			}
		}
		if b.documents == shown && !b.moving {
			b.waited = true
			if err := read(); b.documents == shown {
				return err
			}
		}
	}
}

// html returns the page as it stands, written the way --dump-dom writes it.
func (b *chrome) html() ([]byte, error) {
	const written = `(document.doctype ? new XMLSerializer().serializeToString(document.doctype) + '\n' : '') + document.documentElement.outerHTML`
	var answer struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := b.call("Runtime.evaluate", map[string]any{"expression": written, "returnByValue": true}, &answer); err != nil {
		return nil, err
	}
	return []byte(answer.Result.Value), nil
}

// png returns a picture of the page in a window of the given size ("1440,900").
func (b *chrome) png(viewport string) ([]byte, error) {
	params := map[string]any{"format": "png"}
	var width, height int
	if n, _ := fmt.Sscanf(viewport, "%d,%d", &width, &height); n == 2 && width > 0 && height > 0 {
		params["clip"] = map[string]any{"x": 0, "y": 0, "width": width, "height": height, "scale": 1}
		// A window is as large as --window-size says, and the page in it can be smaller. A Chrome
		// that does not take this command keeps the size it has.
		var window struct {
			ID int `json:"windowId"`
		}
		if err := b.call("Browser.getWindowForTarget", nil, &window); err == nil {
			_ = b.call("Browser.setContentsSize", map[string]any{"windowId": window.ID, "width": width, "height": height}, nil)
		}
	}
	var picture struct {
		Data []byte `json:"data"`
	}
	if err := b.call("Page.captureScreenshot", params, &picture); err != nil {
		return nil, err
	}
	return picture.Data, nil
}
