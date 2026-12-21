package upkeep

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestUpkeepCanonicalBotUserAgentAndWorkerEnvIsolation(t *testing.T) {
	t.Setenv("TIDED_HOME", "/secret/store")
	t.Setenv("HOME", "/secret/home")
	for _, kv := range sanitizedUpkeepWorkerEnv(t.TempDir()) {
		if strings.HasPrefix(kv, "TIDED_HOME=") || strings.HasPrefix(kv, "HOME=") {
			t.Fatalf("sanitizedUpkeepWorkerEnv leaked sensitive var: %s", kv)
		}
	}

	var seenUA string
	f := newFetcher()
	f.delay = 0
	f.client = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			seenUA = r.Header.Get("User-Agent")
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("User-agent: *\nAllow: /\n")),
			}, nil
		}),
	}
	_, status, _, err := f.get(context.Background(), "https://www.churchofjesuschrist.org/robots.txt", 4096)
	if err != nil || status != 200 {
		t.Fatalf("f.get = (%d, %v)", status, err)
	}
	if seenUA != "TIDED/0.1 (+https://tided.io/bot)" {
		t.Fatalf("upkeep User-Agent = %q, want TIDED/0.1 (+https://tided.io/bot)", seenUA)
	}
}
