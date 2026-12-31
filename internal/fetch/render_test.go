package fetch

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// Chrome brings a new profile up to date when it starts, and every fetch has a new profile. It also
// looks for its own key in the user's keychain. Both uses of the built-in browser start it without
// the one and the other.
func TestBuiltInBrowserStartsWithoutUpdatesOrAKeychainKey(t *testing.T) {
	for name, start := range map[string]func(*Client) ([]byte, error){
		"text": func(c *Client) ([]byte, error) {
			page, _, _, err := c.FetchRendered(context.Background(), standInAddress, 64<<10, "")
			return page, err
		},
		"picture": func(c *Client) ([]byte, error) {
			picture, _, err := c.FetchScreenshot(context.Background(), standInAddress, 64<<10, "", 0, "")
			return picture, err
		},
	} {
		c, log := standInChrome(t, "opens a dialog")
		got, err := start(c)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if want := map[string]string{"text": "<p>the page</p>", "picture": "picture of <p>the page</p>"}[name]; string(got) != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
		// The User-Agent has spaces in it, and no other argument does.
		started := log()[0]
		if !strings.Contains(started, " --user-agent="+UserAgent+" ") {
			t.Errorf("%s: Chrome is started without TIDED's User-Agent: %q", name, started)
		}
		wants := []string{"--headless", "--remote-debugging-pipe", "--disable-background-networking", "--disable-component-update", "--block-new-web-contents", "--use-mock-keychain", "--password-store=basic"}
		if name == "picture" {
			wants = append(wants, "--window-size="+DefaultScreenshotViewport)
		}
		for _, want := range wants {
			if !slices.Contains(strings.Fields(started), want) {
				t.Errorf("%s: Chrome is started without %s: %q", name, want, started)
			}
		}
	}
}

// A page that is wanted as text and as a picture is one page, and one visit.
func TestBuiltInBrowserTakesTextAndPictureInOneVisit(t *testing.T) {
	c, log := standInChrome(t, "stays")
	resp := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{
		Source: standInAddress, Shape: "page", MaxBytes: 64 << 10, Render: true, Tools: []string{ToolScreenshot},
	})
	if resp.Outcome != OutcomeFetched || resp.FinalURL != standInAddress {
		t.Fatalf("got %s, %s at %q", resp.Outcome, resp.Error, resp.FinalURL)
	}
	files := map[string]string{}
	for _, f := range resp.Files {
		files[f.Path] = string(f.Content)
	}
	if !strings.Contains(files["index"], "JS_HYDRATED_VALUE") || !strings.HasPrefix(files["screenshot.png"], "picture of ") {
		t.Errorf("the page came back as %q", files)
	}
	starts, asked := 0, 0
	for _, line := range log() {
		if strings.HasPrefix(line, "args ") {
			starts++
		}
		if strings.HasPrefix(line, "asked ") {
			asked++
		}
	}
	if starts != 1 || asked != 1 {
		t.Errorf("the browser was started %d times and asked for the page %d times, want once", starts, asked)
	}
}
