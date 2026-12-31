package fetch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/netguard"
)

func isExecutableFile(path string) bool {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return st.Mode()&0o111 != 0
}

// ErrNoBrowser is returned when render=true is requested without an available Chrome/Chromium binary (R-20, §5.2).
var ErrNoBrowser = errors.New("errored: no browser")

// FindBrowser locates a headless-capable Chrome or Chromium binary.
// Precedence: explicit path argument, then $TIDED_BROWSER ("none"/"disabled" fails closed with ErrNoBrowser),
// then standard platform install paths and PATH lookup.
func FindBrowser(explicit string) (string, error) {
	cand := strings.TrimSpace(explicit)
	if cand == "" {
		cand = strings.TrimSpace(os.Getenv("TIDED_BROWSER"))
	}
	if cand != "" {
		lower := strings.ToLower(cand)
		if lower == "none" || lower == "disabled" || lower == "off" {
			return "", ErrNoBrowser
		}
		if p, err := exec.LookPath(cand); err == nil {
			if abs, absErr := filepath.Abs(p); absErr == nil {
				return abs, nil
			}
			return p, nil
		}
		if isExecutableFile(cand) {
			if abs, absErr := filepath.Abs(cand); absErr == nil {
				return abs, nil
			}
			return cand, nil
		}
		return "", ErrNoBrowser
	}

	var candidates []string
	switch runtime.GOOS {
	case "darwin":
		candidates = []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
			"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
			"google-chrome",
			"chromium",
		}
	case "windows":
		candidates = []string{
			`C:\Program Files\Google\Chrome\Application\chrome.exe`,
			`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
			"chrome.exe",
			"chromium.exe",
		}
	default:
		candidates = []string{
			"google-chrome",
			"google-chrome-stable",
			"chromium",
			"chromium-browser",
		}
	}
	for _, c := range candidates {
		if p, err := exec.LookPath(c); err == nil {
			return p, nil
		}
		if isExecutableFile(c) {
			return c, nil
		}
	}
	return "", ErrNoBrowser
}

// FetchRendered fetches a URL using an available headless Chrome/Chromium binary after verifying
// robots.txt and enforcing per-origin politeness and maxBytes. Never silently downgrades to HTTP.
func (c *Client) FetchRendered(ctx context.Context, rawURL string, maxBytes int, browserPath string) ([]byte, string, string, error) {
	return c.FetchRenderedWithWait(ctx, rawURL, maxBytes, browserPath, DefaultRenderWaitMS)
}

// FetchRenderedWithWait fetches a rendered URL honoring an optional JS render wait budget in milliseconds.
func (c *Client) FetchRenderedWithWait(ctx context.Context, rawURL string, maxBytes int, browserPath string, waitMS int) ([]byte, string, string, error) {
	page, err := c.visit(ctx, rawURL, maxBytes, browserPath, waitMS, "", true)
	if err != nil {
		return nil, "", "", err
	}
	return page.html, "text/html", page.address, nil
}

// FetchScreenshot captures a viewport PNG of rawURL using local headless Chrome/Chromium after
// verifying robots.txt and per-origin politeness. Fails closed with ErrNoBrowser when absent.
func (c *Client) FetchScreenshot(ctx context.Context, rawURL string, maxBytes int, browserPath string, waitMS int, viewport string) ([]byte, string, error) {
	page, err := c.visit(ctx, rawURL, maxBytes, browserPath, waitMS, viewportOr(viewport), false)
	return page.png, page.address, err
}

// FetchRenderedWithScreenshot is FetchRenderedWithWait and FetchScreenshot in one visit to the page.
func (c *Client) FetchRenderedWithScreenshot(ctx context.Context, rawURL string, maxBytes int, browserPath string, waitMS int, viewport string) (html, png []byte, finalURL string, err error) {
	page, err := c.visit(ctx, rawURL, maxBytes, browserPath, waitMS, viewportOr(viewport), true)
	return page.html, page.png, page.address, err
}

func viewportOr(viewport string) string {
	if strings.TrimSpace(viewport) == "" {
		return DefaultScreenshotViewport
	}
	return viewport
}

// visited is what one visit of the built-in browser brings back.
type visited struct {
	html, png []byte
	address   string
}

// visit opens rawURL in the built-in browser once and takes its document, when text is asked for,
// and its picture, when there is a viewport. It returns both or an error.
func (c *Client) visit(ctx context.Context, rawURL string, maxBytes int, browserPath string, waitMS int, viewport string, text bool) (visited, error) {
	if maxBytes <= 0 {
		maxBytes = MaxBytes
	}
	// take reads one of the two, and holds it to the limit of the fetch.
	take := func(what string, read func() ([]byte, error)) ([]byte, error) {
		got, err := read()
		if err == nil && len(got) > maxBytes || errors.Is(err, errMessageTooLong) {
			return nil, fmt.Errorf("%s %w", what, errMessageTooLong)
		}
		return got, err
	}
	var page visited
	address, err := c.inBrowser(ctx, rawURL, maxBytes, browserPath, waitMS, viewport, func(b *chrome) (err error) {
		if text {
			if page.html, err = take("rendered body", b.html); err != nil {
				return err
			}
		}
		if viewport != "" {
			page.png, err = take("screenshot", func() ([]byte, error) { return b.png(viewport) })
			if err == nil && len(page.png) == 0 {
				err = errors.New("the picture is empty")
			}
		}
		return err
	})
	if err != nil {
		return visited{}, err
	}
	page.address = address
	return page, nil
}

// inBrowser opens rawURL in a Chrome of its own, after the checks a fetch makes before it asks a
// site for anything, and runs read on the page when it has settled. The page is shown in a window of
// the size viewport, or, without one, loaded for its text alone. It returns the address it opened.
// Every failure of the browser is typed.
func (c *Client) inBrowser(ctx context.Context, rawURL string, maxBytes int, browserPath string, waitMS int, viewport string, read func(*chrome) error) (string, error) {
	if waitMS <= 0 {
		waitMS = DefaultRenderWaitMS
	}
	waitMS = min(waitMS, int(MaxRenderWait/time.Millisecond))
	u, err := parseWebURL(rawURL)
	if err != nil {
		return "", err
	}
	bin, err := FindBrowser(browserPath)
	if err != nil {
		return "", err
	}
	if err := c.checkRobots(ctx, u); err != nil {
		return "", err
	}
	if err := c.validateRenderTarget(ctx, u); err != nil {
		return "", fmt.Errorf("%s: render target blocked: %w", u.String(), err)
	}
	origin := originOf(u)
	release, err := c.acquireOrigin(ctx, origin)
	if err != nil {
		return "", err
	}
	defer release()
	if err := c.waitForOrigin(ctx, origin); err != nil {
		return "", err
	}

	profileDir, err := os.MkdirTemp("", "tided-render-*")
	if err != nil {
		return "", fmt.Errorf("render profile dir: %w", err)
	}
	defer os.RemoveAll(profileDir)
	rctx, cancel := context.WithTimeout(ctx, 45*time.Second+time.Duration(waitMS)*time.Millisecond)
	defer cancel()

	show := "--window-size=" + viewport
	if viewport == "" {
		// An image that is refused can have its page ask for it again. This way none is asked for.
		show = "--blink-settings=imagesEnabled=false"
	}
	// JSON writes a character in up to six bytes, and other words stand around the page.
	b, err := startChrome(rctx, bin, profileDir, 6*maxBytes+(1<<20), show)
	if err != nil {
		err = fmt.Errorf("render start: %w", err)
		if start := (startError{}); errors.As(err, &start) {
			err = failedConfig(ReasonNoBrowser, err)
		}
		return "", err
	}
	b.textOnly = viewport == ""
	if err = b.open(u.String()); err == nil {
		err = b.settled(waitMS, func() error { return read(b) })
	}
	if err != nil {
		// Chrome is ended when the time for the whole fetch is over.
		if errors.Is(rctx.Err(), context.DeadlineExceeded) {
			err = errPageLate
		}
		var typed *FetchError
		switch {
		case errors.As(err, &typed):
		case errors.Is(err, errMessageTooLong):
			err = failedConfig(ReasonTooLarge, fmt.Errorf("%s: %w (%d bytes)", u.String(), err, maxBytes))
		case errors.Is(err, errPageLate):
			err = failed(OutcomeFailedRetryable, ReasonTimeout, 0, fmt.Errorf("%s: render failed: %w", u.String(), err))
		default:
			err = failed(OutcomeFailedRetryable, ReasonRenderFailed, 0, fmt.Errorf("%s: render failed: %w", u.String(), err))
		}
	}
	said := b.quit(cancel)
	if errors.Is(err, errChromeGone) && said != "" {
		if len(said) > 200 {
			said = said[:200]
		}
		var typed *FetchError
		if errors.As(err, &typed) {
			typed.Err = fmt.Errorf("%w: %s", typed.Err, said)
		}
	}
	return u.String(), err
}

func (c *Client) validateRenderTarget(ctx context.Context, u *url.URL) error {
	p := c.netPolicy()
	if err := netguard.ValidateHost(u.Hostname(), p); err != nil {
		return err
	}
	// Resolve and validate DNS when using a real network transport; offline mock RoundTrippers
	// in unit tests (e.g. example.invalid) still passed ValidateHost above.
	if c.HTTPClient == nil || c.HTTPClient.Transport == nil {
		_, err := netguard.ResolveAndValidate(ctx, u.Hostname(), p)
		return err
	}
	if _, ok := c.HTTPClient.Transport.(*http.Transport); ok {
		_, err := netguard.ResolveAndValidate(ctx, u.Hostname(), p)
		return err
	}
	return nil
}
