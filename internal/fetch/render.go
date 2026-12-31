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

// FetchRenderedWithWait fetches a rendered DOM using local headless Chrome/Chromium with a
// bounded virtual-time settle budget (waitMS; <=0 uses DefaultRenderWaitMS, capped at MaxRenderWait).
func (c *Client) FetchRenderedWithWait(ctx context.Context, rawURL string, maxBytes int, browserPath string, waitMS int) ([]byte, string, string, error) {
	if maxBytes <= 0 {
		maxBytes = MaxBytes
	}
	var body []byte
	finalURL, err := c.inBrowser(ctx, rawURL, maxBytes, browserPath, waitMS, "", func(b *chrome) (err error) {
		body, err = b.html()
		return err
	})
	if err == nil && len(body) > maxBytes {
		err = errMessageTooLong
	}
	if errors.Is(err, errMessageTooLong) {
		return nil, "", "", failedConfig(ReasonTooLarge, fmt.Errorf("%s: rendered body exceeds bytes_per_fetch limit (%d bytes)", rawURL, maxBytes))
	}
	if err != nil {
		return nil, "", "", err
	}
	return body, "text/html", finalURL, nil
}

// FetchScreenshot captures a viewport PNG of rawURL using local headless Chrome/Chromium after
// verifying robots.txt and per-origin politeness. Fails closed with ErrNoBrowser when absent.
func (c *Client) FetchScreenshot(ctx context.Context, rawURL string, maxBytes int, browserPath string, waitMS int, viewport string) ([]byte, string, error) {
	if maxBytes <= 0 {
		maxBytes = MaxBytes
	}
	if strings.TrimSpace(viewport) == "" {
		viewport = DefaultScreenshotViewport
	}
	var picture []byte
	finalURL, err := c.inBrowser(ctx, rawURL, maxBytes, browserPath, waitMS, viewport, func(b *chrome) (err error) {
		picture, err = b.png(viewport)
		return err
	})
	if err == nil && len(picture) > maxBytes {
		err = errMessageTooLong
	}
	if errors.Is(err, errMessageTooLong) {
		return nil, "", failedConfig(ReasonTooLarge, fmt.Errorf("%s: screenshot exceeds bytes_per_fetch limit (%d bytes)", rawURL, maxBytes))
	}
	if err != nil {
		return nil, "", err
	}
	if len(picture) == 0 {
		return nil, "", failed(OutcomeFailedRetryable, ReasonRenderFailed, 0, errors.New("screenshot output empty"))
	}
	return picture, finalURL, nil
}

// inBrowser opens rawURL in a Chrome of its own, after the checks a fetch makes before it asks a
// site for anything, and runs read on the page when it has settled. The page is shown in a window of
// the size viewport, or, without one, loaded for its text alone. It returns the address it opened.
// A page over the limit is errMessageTooLong; every other failure of the browser is typed.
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
		return "", fmt.Errorf("render start: %w", err)
	}
	b.textOnly = viewport == ""
	if err = b.open(u.String()); err == nil {
		err = b.settled(waitMS, func() error { return read(b) })
	}
	if err != nil && !errors.Is(err, errMessageTooLong) {
		var typed *FetchError
		if !errors.As(err, &typed) {
			reason := ReasonRenderFailed
			// Chrome is ended when the time for the whole fetch is over.
			if errors.Is(rctx.Err(), context.DeadlineExceeded) {
				err = errPageLate
			}
			if errors.Is(err, errPageLate) {
				reason = ReasonTimeout
			}
			err = failed(OutcomeFailedRetryable, reason, 0, fmt.Errorf("%s: render failed: %w", u.String(), err))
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
