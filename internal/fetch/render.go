package fetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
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

// chromeCommand starts Chrome for one fetch: headless, under TIDED's User-Agent, in a profile that
// is new and is removed afterwards. Chrome brings a new profile up to date when it starts, its
// components, its extensions and its list of trials. Two switches stop that, so that a fetch does
// not ask for Chrome's own updates each time. Two more give it a stand-in for the key it keeps in
// the keychain or keyring of the person who runs it: a profile that is thrown away holds no password.
func chromeCommand(ctx context.Context, bin, profileDir string, waitMS int, more ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, append([]string{
		"--headless",
		"--disable-gpu",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-component-update",
		"--use-mock-keychain",
		"--password-store=basic",
		"--user-data-dir=" + profileDir,
		"--user-agent=" + UserAgent,
		"--virtual-time-budget=" + strconv.Itoa(waitMS),
	}, more...)...)
	netguard.ConfigureSubprocess(cmd)
	return cmd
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
	if waitMS <= 0 {
		waitMS = DefaultRenderWaitMS
	}
	maxWaitMS := int(MaxRenderWait / time.Millisecond)
	if waitMS > maxWaitMS {
		waitMS = maxWaitMS
	}
	u, err := parseWebURL(rawURL)
	if err != nil {
		return nil, "", "", err
	}
	bin, err := FindBrowser(browserPath)
	if err != nil {
		return nil, "", "", err
	}
	if err := c.checkRobots(ctx, u); err != nil {
		return nil, "", "", err
	}
	if err := c.validateRenderTarget(ctx, u); err != nil {
		return nil, "", "", fmt.Errorf("%s: render target blocked: %w", u.String(), err)
	}
	origin := originOf(u)
	release, err := c.acquireOrigin(ctx, origin)
	if err != nil {
		return nil, "", "", err
	}
	defer release()
	if err := c.waitForOrigin(ctx, origin); err != nil {
		return nil, "", "", err
	}

	profileDir, err := os.MkdirTemp("", "tided-render-*")
	if err != nil {
		return nil, "", "", fmt.Errorf("render profile dir: %w", err)
	}
	defer os.RemoveAll(profileDir)

	rctx, cancel := context.WithTimeout(ctx, 45*time.Second+time.Duration(waitMS)*time.Millisecond)
	defer cancel()

	cmd := chromeCommand(rctx, bin, profileDir, waitMS, "--dump-dom", u.String())
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", "", fmt.Errorf("render pipe: %w", err)
	}
	stderr := &limitedBuffer{max: 4 << 10}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, "", "", fmt.Errorf("render start: %w", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(stdout, int64(maxBytes)+1))
	exceeded := len(body) > maxBytes
	if exceeded {
		cancel()
		_ = stdout.Close()
	}
	waitErr := cmd.Wait()
	if exceeded {
		return nil, "", "", failedConfig(ReasonTooLarge, fmt.Errorf("%s: rendered body exceeds bytes_per_fetch limit (%d bytes)", u.String(), maxBytes))
	}
	if readErr != nil {
		return nil, "", "", failed(OutcomeFailedRetryable, ReasonRenderFailed, 0, fmt.Errorf("render read: %w", readErr))
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 200 {
			msg = msg[:200]
		}
		if msg != "" {
			return nil, "", "", renderFailure(rctx, fmt.Errorf("render failed (%v): %s", waitErr, msg))
		}
		return nil, "", "", renderFailure(rctx, fmt.Errorf("render failed: %w", waitErr))
	}
	return body, "text/html", u.String(), nil
}

// FetchScreenshot captures a viewport PNG of rawURL using local headless Chrome/Chromium after
// verifying robots.txt and per-origin politeness. Fails closed with ErrNoBrowser when absent.
func (c *Client) FetchScreenshot(ctx context.Context, rawURL string, maxBytes int, browserPath string, waitMS int, viewport string) ([]byte, string, error) {
	if maxBytes <= 0 {
		maxBytes = MaxBytes
	}
	if waitMS <= 0 {
		waitMS = DefaultRenderWaitMS
	}
	maxWaitMS := int(MaxRenderWait / time.Millisecond)
	if waitMS > maxWaitMS {
		waitMS = maxWaitMS
	}
	if strings.TrimSpace(viewport) == "" {
		viewport = DefaultScreenshotViewport
	}
	u, err := parseWebURL(rawURL)
	if err != nil {
		return nil, "", err
	}
	bin, err := FindBrowser(browserPath)
	if err != nil {
		return nil, "", err
	}
	if err := c.checkRobots(ctx, u); err != nil {
		return nil, "", err
	}
	if err := c.validateRenderTarget(ctx, u); err != nil {
		return nil, "", fmt.Errorf("%s: screenshot target blocked: %w", u.String(), err)
	}
	origin := originOf(u)
	release, err := c.acquireOrigin(ctx, origin)
	if err != nil {
		return nil, "", err
	}
	defer release()
	if err := c.waitForOrigin(ctx, origin); err != nil {
		return nil, "", err
	}

	profileDir, err := os.MkdirTemp("", "tided-shot-*")
	if err != nil {
		return nil, "", fmt.Errorf("screenshot temp dir: %w", err)
	}
	defer os.RemoveAll(profileDir)
	outPath := filepath.Join(profileDir, "screenshot.png")

	rctx, cancel := context.WithTimeout(ctx, 45*time.Second+time.Duration(waitMS)*time.Millisecond)
	defer cancel()

	cmd := chromeCommand(rctx, bin, profileDir, waitMS, "--window-size="+viewport, "--screenshot="+outPath, u.String())
	stderr := &limitedBuffer{max: 4 << 10}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 200 {
			msg = msg[:200]
		}
		if msg != "" {
			return nil, "", renderFailure(rctx, fmt.Errorf("screenshot failed (%v): %s", err, msg))
		}
		return nil, "", renderFailure(rctx, fmt.Errorf("screenshot failed: %w", err))
	}
	f, err := os.Open(outPath)
	if err != nil {
		return nil, "", failed(OutcomeFailedRetryable, ReasonRenderFailed, 0, fmt.Errorf("screenshot output missing: %w", err))
	}
	defer f.Close()
	pngBytes, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, "", fmt.Errorf("screenshot read: %w", err)
	}
	if len(pngBytes) == 0 {
		return nil, "", failed(OutcomeFailedRetryable, ReasonRenderFailed, 0, errors.New("screenshot output empty"))
	}
	if len(pngBytes) > maxBytes {
		return nil, "", failedConfig(ReasonTooLarge, fmt.Errorf("%s: screenshot exceeds bytes_per_fetch limit (%d bytes)", u.String(), maxBytes))
	}
	return pngBytes, u.String(), nil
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

// renderFailure types a failed browser process: a deadline is a timeout, anything else is
// render_failed.
func renderFailure(ctx context.Context, err error) error {
	if ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return failed(OutcomeFailedRetryable, ReasonTimeout, 0, err)
	}
	return failed(OutcomeFailedRetryable, ReasonRenderFailed, 0, err)
}
