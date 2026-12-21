package upkeep

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/netguard"
	"github.com/tided-io/tided/internal/robots"
)

type fetcher struct {
	daemon bool
	client *http.Client
	last   time.Time
	delay  time.Duration
	robots map[string][]byte
}

func newFetcher() *fetcher {
	return &fetcher{delay: time.Second, robots: map[string][]byte{}, client: &http.Client{
		Transport: netguard.NewDefaultSafeTransport(),
		Timeout:   40 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 4 || !allowedURL(req.URL.String()) {
				return errors.New("redirect outside permitted source scope")
			}
			return nil
		},
	}}
}
func (f *fetcher) get(ctx context.Context, raw string, limit int) ([]byte, int, string, error) {
	if !allowedURL(raw) {
		return nil, 0, "", errors.New("URL outside permitted source scope")
	}
	if wait := f.delay - time.Since(f.last); wait > 0 {
		select {
		case <-ctx.Done():
			return nil, 0, "", ctx.Err()
		case <-time.After(wait):
		}
	}
	f.last = time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, 0, "", err
	}
	req.Header.Set("User-Agent", "TIDED/0.1 (+https://tided.io/bot)")
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit+1)))
	if err != nil {
		return nil, resp.StatusCode, "", err
	}
	if len(b) > limit {
		return nil, resp.StatusCode, "", errors.New("response exceeds size limit")
	}
	return b, resp.StatusCode, resp.Header.Get("Content-Type"), nil
}
func (f *fetcher) article(ctx context.Context, raw string) ([]byte, []byte, error) {
	if bin := getIsolatedWorkerBin(); bin != "" {
		return RunArticleWorker(ctx, bin, raw)
	}
	return f.articleInProcess(ctx, raw)
}

func (f *fetcher) articleInProcess(ctx context.Context, raw string) ([]byte, []byte, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, nil, err
	}
	robotsURL := u.Scheme + "://" + u.Host + "/robots.txt"
	rules, ok := f.robots[robotsURL]
	if !ok {
		body, status, _, e := f.get(ctx, robotsURL, 512<<10)
		if e != nil {
			return nil, nil, fmt.Errorf("robots check: %w", e)
		}
		switch {
		case status == 404 || status == 410:
			rules = []byte{}
		case status >= 200 && status < 300:
			rules = body
		default:
			return nil, nil, fmt.Errorf("robots check returned HTTP %d", status)
		}
		f.robots[robotsURL] = rules
	}
	allow, delay := robotsPolicy(string(rules), u.EscapedPath(), u.RawQuery)
	if !allow {
		return nil, nil, errors.New("source disallowed by robots.txt")
	}
	if delay > 60*time.Second {
		return nil, nil, errors.New("robots crawl-delay exceeds this check budget")
	}
	if delay > f.delay {
		f.delay = delay
	}
	body, status, ct, err := f.get(ctx, raw, maxBody)
	if err != nil {
		return nil, nil, err
	}
	if status < 200 || status >= 300 {
		return nil, nil, fmt.Errorf("source returned HTTP %d", status)
	}
	if !strings.Contains(strings.ToLower(ct), "text/html") {
		return nil, nil, errors.New("source is not HTML")
	}
	readable, err := Article(body, raw)
	return body, readable, err
}

// Keep the source-specific bridge on the shared keeper policy evaluator.
func robotsPolicy(text, path, query string) (bool, time.Duration) {
	return robots.Policy(text, path, query)
}
