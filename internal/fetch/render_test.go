package fetch

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// Chrome brings a new profile up to date when it starts, and every fetch has a new profile. It also
// looks for its own key in the user's keychain. Both uses of the built-in browser start it without
// the one and the other.
func TestBuiltInBrowserStartsWithoutUpdatesOrAKeychainKey(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fixture is a shell script")
	}
	dir := t.TempDir()
	browser, args := filepath.Join(dir, "browser"), filepath.Join(dir, "args")
	// It writes its arguments down, and a picture where one is asked for.
	script := `#!/bin/sh
printf '%s\n' "$@" >'` + args + `'
for a; do case $a in --screenshot=*) echo png >"${a#--screenshot=}" ;; esac; done
echo '<p>page</p>'
`
	if err := os.WriteFile(browser, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TIDED_BROWSER", browser)
	c, _, _ := newTestClient(func(*http.Request) (*http.Response, error) {
		return textResponse(http.StatusNotFound, "text/plain", ""), nil
	})
	const page = "https://example.invalid/app"
	for name, start := range map[string]func() error{
		"text": func() error {
			_, _, _, err := c.FetchRendered(context.Background(), page, 64<<10, "")
			return err
		},
		"picture": func() error {
			_, _, err := c.FetchScreenshot(context.Background(), page, 64<<10, "", 0, "")
			return err
		},
	} {
		if err := start(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		written, err := os.ReadFile(args)
		if err != nil {
			t.Fatal(err)
		}
		given := strings.Split(strings.TrimSpace(string(written)), "\n")
		for _, want := range []string{"--headless", "--user-agent=" + UserAgent, "--disable-background-networking", "--disable-component-update",
			"--use-mock-keychain", "--password-store=basic", page} {
			if !slices.Contains(given, want) {
				t.Errorf("%s: Chrome is started without %s: %q", name, want, given)
			}
		}
		if err := os.Remove(args); err != nil {
			t.Fatal(err)
		}
	}
}
