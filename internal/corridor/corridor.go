// Package corridor implements local zero-infrastructure change-detection watchers (DR-007):
// conditional HTTP headers (HEAD), sitemap.xml <lastmod>, RSS/Atom feeds, and hub link-set diffs.
// When a corridor signal indicates a watched module changed, it records a causal invalidation
// (invalidated_at, invalidated_by, event_seq) in the store without mutating tided.toml.
package corridor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/charset"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/netguard"
	"github.com/tided-io/tided/internal/store"
)

const (
	DetectorAuto    = "auto"
	DetectorHeaders = "headers"
	DetectorSitemap = "sitemap"
	DetectorFeed    = "feed"
	DetectorHub     = "hub"

	maxCorridorBytes = 4 << 20
)

// Options configures a local corridor change-detection check.
type Options struct {
	Detector string // auto | headers | sitemap | feed | hub
	HubURL   string // optional sitemap, feed, or hub index URL
	Client   *fetch.Client
	Now      func() time.Time
}

// Result reports the outcome of one corridor check against a module.
type Result struct {
	Project     string `json:"project"`
	Module      string `json:"module"`
	Source      string `json:"source"`
	Detector    string `json:"detector"`
	TargetURL   string `json:"target_url"`
	Changed     bool   `json:"changed"`
	Invalidated bool   `json:"invalidated"`
	EventSeq    uint64 `json:"event_seq,omitempty"`
	Reason      string `json:"reason"`
	CheckedAt   string `json:"checked_at"`
}

// CheckModule evaluates a local corridor detector against module m and causally invalidates it
// via store.Invalidate when a change signal newer than st.FreshAsOf is observed.
func CheckModule(ctx context.Context, m store.Module, st store.State, opts Options) (Result, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	now := nowFn().UTC()
	det := strings.ToLower(strings.TrimSpace(opts.Detector))
	if det == "" {
		det = DetectorAuto
	}
	c := opts.Client
	if c == nil {
		c = fetch.NewClient()
	}

	res := Result{
		Project:   m.Project,
		Module:    m.Name,
		Source:    m.Source,
		Detector:  det,
		TargetURL: m.Source,
		CheckedAt: now.Format(time.RFC3339),
	}

	if m.Shape == "folder" {
		res.Reason = "folder modules use local filesystem checks"
		return res, nil
	}

	switch det {
	case DetectorAuto:
		if strings.TrimSpace(opts.HubURL) != "" {
			// Probe hub/feed URL automatically based on Content-Type.
			return checkHubOrFeed(ctx, c, m, st, strings.TrimSpace(opts.HubURL), true, now)
		}
		if smRes, matched, err := checkSitemap(ctx, c, m, st, "", now); err == nil && matched {
			return smRes, nil
		}
		return checkHeaders(ctx, c, m, st, now)
	case DetectorHeaders:
		return checkHeaders(ctx, c, m, st, now)
	case DetectorSitemap:
		smRes, _, err := checkSitemap(ctx, c, m, st, strings.TrimSpace(opts.HubURL), now)
		return smRes, err
	case DetectorFeed:
		target := strings.TrimSpace(opts.HubURL)
		if target == "" {
			target = m.Source
		}
		return checkHubOrFeed(ctx, c, m, st, target, true, now)
	case DetectorHub:
		target := strings.TrimSpace(opts.HubURL)
		if target == "" {
			return res, errors.New("detector=hub requires -hub-url")
		}
		return checkHubOrFeed(ctx, c, m, st, target, false, now)
	default:
		return res, fmt.Errorf("unknown corridor detector %q (want auto, headers, sitemap, feed, or hub)", det)
	}
}

func checkHeaders(ctx context.Context, c *fetch.Client, m store.Module, st store.State, now time.Time) (Result, error) {
	res := Result{
		Project:   m.Project,
		Module:    m.Name,
		Source:    m.Source,
		Detector:  DetectorHeaders,
		TargetURL: m.Source,
		CheckedAt: now.Format(time.RFC3339),
	}
	u, err := url.Parse(strings.TrimSpace(m.Source))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return res, fmt.Errorf("invalid module URL %q", m.Source)
	}
	if rep, rerr := c.RobotsInfo(ctx, u.String()); rerr != nil {
		return res, rerr
	} else if !rep.Allowed {
		return res, fmt.Errorf("%s: disallowed by robots.txt", u.String())
	}

	hc := c.HTTPClient
	if hc == nil {
		hc = &http.Client{
			Transport:     netguard.NewDefaultSafeTransport(),
			Timeout:       30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u.String(), nil)
	if err != nil {
		return res, err
	}
	req.Header.Set("User-Agent", fetch.UserAgent)
	if st.ETag != "" {
		req.Header.Set("If-None-Match", st.ETag)
	}
	if st.LastModified != "" {
		req.Header.Set("If-Modified-Since", st.LastModified)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return res, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		res.Reason = "HTTP 304 Not Modified"
		return res, nil
	}
	if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
		res.Reason = fmt.Sprintf("HEAD unsupported (HTTP %d)", resp.StatusCode)
		return res, nil
	}
	if resp.StatusCode >= 400 {
		return res, fmt.Errorf("%s: HEAD returned HTTP %d", u.String(), resp.StatusCode)
	}

	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	lm := strings.TrimSpace(resp.Header.Get("Last-Modified"))
	changed := false
	reason := "headers unchanged"

	if etag != "" && st.ETag != "" && etag != st.ETag {
		changed = true
		reason = fmt.Sprintf("ETag changed (%s -> %s)", st.ETag, etag)
	} else if lm != "" && st.LastModified != "" && lm != st.LastModified {
		if parsed, perr := http.ParseTime(lm); perr == nil && !st.FreshAsOf.IsZero() && parsed.UTC().After(st.FreshAsOf) {
			changed = true
			reason = fmt.Sprintf("Last-Modified advanced (%s)", lm)
		} else if parsedPrev, perr2 := http.ParseTime(st.LastModified); perr2 == nil {
			if parsed, perr := http.ParseTime(lm); perr == nil && parsed.After(parsedPrev) {
				changed = true
				reason = fmt.Sprintf("Last-Modified changed (%s)", lm)
			}
		}
	} else if lm != "" && st.LastModified == "" && !st.FreshAsOf.IsZero() {
		if parsed, perr := http.ParseTime(lm); perr == nil && parsed.UTC().After(st.FreshAsOf) {
			changed = true
			reason = fmt.Sprintf("Last-Modified newer than fresh_as_of (%s)", lm)
		}
	}

	res.Changed = changed
	res.Reason = reason
	if changed {
		seq, ierr := store.Invalidate(m.Project, m.Name, "corridor:headers", now)
		if ierr != nil {
			return res, ierr
		}
		res.Invalidated = true
		res.EventSeq = seq
	}
	return res, nil
}

type xmlURLSet struct {
	URLs []struct {
		Loc     string `xml:"loc"`
		LastMod string `xml:"lastmod"`
	} `xml:"url"`
}

func parseFlexibleTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05-07:00",
		"2006-01-02T15:04:05Z",
		"2006-01-02",
		time.RFC1123Z,
		time.RFC1123,
		time.RFC822Z,
		time.RFC822,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func checkSitemap(ctx context.Context, c *fetch.Client, m store.Module, st store.State, explicitSitemap string, now time.Time) (Result, bool, error) {
	u, err := url.Parse(strings.TrimSpace(m.Source))
	if err != nil || u.Host == "" {
		return Result{}, false, fmt.Errorf("invalid source URL %q", m.Source)
	}
	candidates := []string{}
	if explicitSitemap != "" {
		candidates = append(candidates, explicitSitemap)
	} else {
		if rep, rerr := c.RobotsInfo(ctx, u.String()); rerr == nil && len(rep.Sitemaps) > 0 {
			candidates = append(candidates, rep.Sitemaps[0])
		}
		candidates = append(candidates, u.Scheme+"://"+u.Host+"/sitemap.xml")
	}

	normTarget := strings.TrimRight(strings.TrimSpace(m.Source), "/")
	res := Result{
		Project:   m.Project,
		Module:    m.Name,
		Source:    m.Source,
		Detector:  DetectorSitemap,
		CheckedAt: now.Format(time.RFC3339),
	}

	seen := map[string]bool{}
	for _, smURL := range candidates {
		if smURL == "" || seen[smURL] {
			continue
		}
		seen[smURL] = true
		res.TargetURL = smURL
		fetched, ferr := c.FetchConditional(ctx, smURL, maxCorridorBytes, "", "")
		if ferr != nil {
			continue
		}
		text, _ := fetched.Text()
		var urlset xmlURLSet
		if xerr := charset.NewXMLDecoder(text).Decode(&urlset); xerr != nil {
			continue
		}
		for _, entry := range urlset.URLs {
			if strings.TrimRight(strings.TrimSpace(entry.Loc), "/") != normTarget {
				continue
			}
			lm, ok := parseFlexibleTime(entry.LastMod)
			if !ok {
				res.Reason = "matched in sitemap without parseable <lastmod>"
				return res, true, nil
			}
			if st.FreshAsOf.IsZero() || lm.After(st.FreshAsOf) {
				seq, ierr := store.Invalidate(m.Project, m.Name, "corridor:sitemap", now)
				if ierr != nil {
					return res, true, ierr
				}
				res.Changed = true
				res.Invalidated = true
				res.EventSeq = seq
				res.Reason = fmt.Sprintf("sitemap <lastmod> %s newer than fresh_as_of", lm.Format(time.RFC3339))
				return res, true, nil
			}
			res.Reason = fmt.Sprintf("sitemap <lastmod> %s not newer than fresh_as_of", lm.Format(time.RFC3339))
			return res, true, nil
		}
	}
	res.Reason = "module URL not listed in sitemap"
	return res, false, nil
}

type rssFeed struct {
	Channel struct {
		Items []struct {
			Link    string `xml:"link"`
			PubDate string `xml:"pubDate"`
		} `xml:"item"`
	} `xml:"channel"`
}

type atomFeed struct {
	Updated string `xml:"updated"`
	Entries []struct {
		Updated string `xml:"updated"`
		Links   []struct {
			Href string `xml:"href,attr"`
		} `xml:"link"`
	} `xml:"entry"`
}

func checkHubOrFeed(ctx context.Context, c *fetch.Client, m store.Module, st store.State, targetURL string, preferFeed bool, now time.Time) (Result, error) {
	det := DetectorHub
	if preferFeed {
		det = DetectorFeed
	}
	res := Result{
		Project:   m.Project,
		Module:    m.Name,
		Source:    m.Source,
		Detector:  det,
		TargetURL: targetURL,
		CheckedAt: now.Format(time.RFC3339),
	}
	fetched, err := c.FetchConditional(ctx, targetURL, maxCorridorBytes, "", "")
	if err != nil {
		return res, err
	}

	text, _ := fetched.Text()
	ct := strings.ToLower(fetched.ContentType)
	isXML := strings.Contains(ct, "xml") || strings.Contains(ct, "rss") || strings.Contains(ct, "atom") ||
		strings.HasPrefix(strings.TrimSpace(string(text)), "<?xml") ||
		strings.Contains(strings.ToLower(string(text[:min(256, len(text))])), "<rss") ||
		strings.Contains(strings.ToLower(string(text[:min(256, len(text))])), "<feed")

	if preferFeed && isXML {
		res.Detector = DetectorFeed
		normTarget := strings.TrimRight(strings.TrimSpace(m.Source), "/")
		var newest time.Time
		var matchedLink bool

		var rf rssFeed
		if charset.NewXMLDecoder(text).Decode(&rf) == nil && len(rf.Channel.Items) > 0 {
			for _, it := range rf.Channel.Items {
				t, ok := parseFlexibleTime(it.PubDate)
				if strings.TrimRight(strings.TrimSpace(it.Link), "/") == normTarget {
					matchedLink = true
					if ok && t.After(newest) {
						newest = t
					}
				} else if !matchedLink && ok && t.After(newest) {
					newest = t
				}
			}
		} else {
			var af atomFeed
			if charset.NewXMLDecoder(text).Decode(&af) == nil {
				if t, ok := parseFlexibleTime(af.Updated); ok && t.After(newest) {
					newest = t
				}
				for _, e := range af.Entries {
					t, ok := parseFlexibleTime(e.Updated)
					for _, l := range e.Links {
						if strings.TrimRight(strings.TrimSpace(l.Href), "/") == normTarget {
							matchedLink = true
						}
					}
					if ok && t.After(newest) {
						newest = t
					}
				}
			}
		}
		if !newest.IsZero() && (st.FreshAsOf.IsZero() || newest.After(st.FreshAsOf)) {
			seq, ierr := store.Invalidate(m.Project, m.Name, "corridor:feed", now)
			if ierr != nil {
				return res, ierr
			}
			res.Changed = true
			res.Invalidated = true
			res.EventSeq = seq
			res.Reason = fmt.Sprintf("feed timestamp %s newer than fresh_as_of", newest.Format(time.RFC3339))
			return res, nil
		}
		res.Reason = "feed has no item newer than fresh_as_of"
		return res, nil
	}

	// Hub link-set digest diff (HTML index/hub page).
	res.Detector = DetectorHub
	links := fetch.Links(text, fetched.FinalURL)
	sum := sha256.Sum256(links)
	digest := hex.EncodeToString(sum[:])

	prev := store.GetCorridorState(m.Project, m.Name)
	_ = store.PutCorridorState(m.Project, m.Name, store.CorridorState{
		Detector:  DetectorHub,
		TargetURL: targetURL,
		Digest:    digest,
		CheckedAt: now,
	})
	if prev.Digest == "" || prev.TargetURL != targetURL {
		res.Reason = "recorded initial hub link-set baseline"
		return res, nil
	}
	if prev.Digest != digest {
		seq, ierr := store.Invalidate(m.Project, m.Name, "corridor:hub", now)
		if ierr != nil {
			return res, ierr
		}
		res.Changed = true
		res.Invalidated = true
		res.EventSeq = seq
		res.Reason = "hub link-set digest changed"
		return res, nil
	}
	res.Reason = "hub link-set unchanged"
	return res, nil
}
