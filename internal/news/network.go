package news

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/netguard"
	"github.com/tided-io/tided/internal/robots"
)

type FetchError struct {
	Reason  string
	RetryAt time.Time
}

func (e *FetchError) Error() string { return e.Reason }

type capture struct {
	Body      []byte
	URL, MIME string
	Redirects []string
}
type fetcher struct {
	client                        *http.Client
	origins                       map[string]bool
	rules                         map[string]string
	last                          map[string]time.Time
	delays                        map[string]time.Duration
	interval                      time.Duration
	maxBytes, remaining, requests int
}

func newFetcher(source string, c Config, maxBytes int) (*fetcher, error) {
	if err := c.Validate(source); err != nil {
		return nil, err
	}
	c = c.Defaults()
	u, _ := webURL(source)
	allowed := map[string]bool{origin(u): true}
	for _, raw := range c.AllowedOrigins {
		v, _ := webURL(raw)
		allowed[origin(v)] = true
	}
	interval, _ := time.ParseDuration(c.MinInterval)
	if maxBytes <= 0 {
		return nil, fmt.Errorf("news bytes_per_fetch must be positive")
	}
	tr := netguard.NewDefaultSafeTransport()
	tr.Proxy = nil // explicit public-source requests do not inherit ambient proxy credentials
	return &fetcher{
		client:  &http.Client{Transport: tr, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		origins: allowed, rules: map[string]string{}, last: map[string]time.Time{}, delays: map[string]time.Duration{},
		interval: interval, maxBytes: min(maxBytes, MaxBodyBytes), remaining: MaxSnapshotBytes,
	}, nil
}
func (f *fetcher) allowed(raw string) (*url.URL, error) {
	u, e := webURL(raw)
	if e != nil {
		return nil, e
	}
	if !f.origins[origin(u)] {
		return nil, fmt.Errorf("news URL outside configured origins")
	}
	return u, nil
}
func retryTime(header string, now time.Time) time.Time {
	if n, e := strconv.ParseInt(strings.TrimSpace(header), 10, 64); e == nil && n >= 0 {
		// Keep an overflowing duration from wrapping into an immediate retry.
		if n > int64((365*24*time.Hour)/time.Second) {
			n = int64((365 * 24 * time.Hour) / time.Second)
		}
		return now.Add(time.Duration(n) * time.Second)
	}
	if t, e := http.ParseTime(header); e == nil && t.After(now) {
		return t
	}
	return now.Add(time.Minute)
}
func (f *fetcher) request(ctx context.Context, u *url.URL, limit int) ([]byte, int, http.Header, error) {
	if f.requests >= 64 {
		return nil, 0, nil, fmt.Errorf("news request limit reached")
	}
	o := origin(u)
	delay := max(f.interval, f.delays[o])
	wait := delay - time.Since(f.last[o])
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, 0, nil, ctx.Err()
		case <-timer.C:
		}
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if e != nil {
		return nil, 0, nil, e
	}
	req.Header.Set("User-Agent", "TIDED/0.1 (+https://tided.io/bot)")
	req.Header.Set("Accept", "text/html, application/rss+xml, application/atom+xml, application/xml, text/xml")
	f.requests++
	f.last[o] = time.Now()
	resp, e := f.client.Do(req)
	if e != nil {
		return nil, 0, nil, e
	}
	defer resp.Body.Close()
	if resp.StatusCode == 429 || resp.StatusCode == 503 {
		return nil, resp.StatusCode, resp.Header, &FetchError{Reason: fmt.Sprintf("news HTTP %d; retry deferred", resp.StatusCode), RetryAt: retryTime(resp.Header.Get("Retry-After"), time.Now())}
	}
	limit = min(limit, f.remaining)
	if limit <= 0 {
		return nil, resp.StatusCode, resp.Header, fmt.Errorf("news run byte limit reached")
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	f.remaining -= len(b)
	if e != nil {
		return nil, resp.StatusCode, resp.Header, e
	}
	if len(b) > limit {
		return nil, resp.StatusCode, resp.Header, fmt.Errorf("news response exceeds byte limit")
	}
	return b, resp.StatusCode, resp.Header, nil
}
func (f *fetcher) policy(ctx context.Context, u *url.URL) error {
	o := origin(u)
	rules, ok := f.rules[o]
	if !ok {
		r, _ := url.Parse(o + "/robots.txt")
		b, status, _, e := f.request(ctx, r, min(f.maxBytes, 512<<10))
		if e != nil {
			return fmt.Errorf("news robots: %w", e)
		}
		switch {
		case status == 404 || status == 410:
			rules = ""
		case status >= 200 && status < 300:
			rules = string(b)
		default:
			return fmt.Errorf("news robots returned HTTP %d (redirects are not followed)", status)
		}
		f.rules[o] = rules
	}
	allowed, delay := robots.Policy(rules, u.EscapedPath(), u.RawQuery)
	if !allowed {
		return fmt.Errorf("news URL disallowed by robots.txt")
	}
	if delay > time.Minute {
		return fmt.Errorf("news robots delay exceeds run budget")
	}
	f.delays[o] = max(delay, f.delays[o])
	return nil
}
func (f *fetcher) get(ctx context.Context, raw string) (capture, error) {
	var c capture
	u, e := f.allowed(raw)
	if e != nil {
		return c, e
	}
	seen := map[string]bool{}
	for hop := 0; hop < 5; hop++ {
		if seen[u.String()] {
			return c, fmt.Errorf("news redirect loop")
		}
		seen[u.String()] = true
		if e = f.policy(ctx, u); e != nil {
			return c, e
		}
		b, status, h, e := f.request(ctx, u, f.maxBytes)
		if e != nil {
			return c, e
		}
		if status >= 300 && status < 400 {
			location := h.Get("Location")
			if location == "" {
				return c, fmt.Errorf("news redirect missing location")
			}
			next, e := u.Parse(location)
			if e != nil {
				return c, fmt.Errorf("news invalid redirect")
			}
			next, e = f.allowed(next.String())
			if e != nil {
				return c, e
			}
			c.Redirects = append(c.Redirects, u.String())
			u = next
			continue
		}
		if status < 200 || status >= 300 {
			return c, fmt.Errorf("news source returned HTTP %d", status)
		}
		if len(b) == 0 {
			return c, errors.New("news source returned an empty body")
		}
		c.Body, c.URL, c.MIME = b, u.String(), strings.ToLower(strings.TrimSpace(strings.SplitN(h.Get("Content-Type"), ";", 2)[0]))
		return c, nil
	}
	return c, fmt.Errorf("news redirect limit reached")
}
