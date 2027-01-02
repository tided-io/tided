package fetch

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/net/html"

	"github.com/tided-io/tided/internal/store"
	"github.com/tided-io/tided/internal/weburl"
)

// DefaultMaxPages caps multi-page crawls (`shape = "pages"`) when not configured in tided.toml.
const DefaultMaxPages = 100

// PagesOptions configures a bounded same-origin prefix crawl (`shape = "pages"`).
type PagesOptions struct {
	MaxBytes    int
	MaxPages    int
	Include     []string
	Exclude     []string
	Render      bool
	BrowserPath string
}

func prefixDir(p string) string {
	if p == "" || p == "/" {
		return "/"
	}
	if strings.HasSuffix(p, "/") {
		return p
	}
	dir := path.Dir(p)
	if !strings.HasSuffix(dir, "/") {
		dir += "/"
	}
	return dir
}

func storePathForURL(u *url.URL) string {
	p := strings.TrimPrefix(u.Path, "/")
	if p == "" || strings.HasSuffix(p, "/") {
		p += store.Path
	}
	if u.RawQuery != "" {
		safeQ := strings.NewReplacer("/", "_", "\\", "_", "..", "_").Replace(u.RawQuery)
		p += "?" + safeQ
	}
	return p
}

// extractHrefs returns the addresses the links of a page lead to. from is the encoding the page was
// converted from, "" when it is as it came.
func extractHrefs(body []byte, from string, base *url.URL) []*url.URL {
	z := html.NewTokenizer(bytes.NewReader(body))
	var out []*url.URL
	skipDepth := 0
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return out
		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			tag := strings.ToLower(string(name))
			if tt == html.StartTagToken && (tag == "script" || tag == "style" || tag == "noscript" || tag == "template") {
				skipDepth++
				continue
			}
			if skipDepth > 0 || tag != "a" || !hasAttr {
				continue
			}
			for {
				k, v, more := z.TagAttr()
				if strings.EqualFold(string(k), "href") {
					raw := strings.TrimSpace(string(v))
					if raw != "" && !strings.HasPrefix(raw, "#") {
						if rel, err := base.Parse(weburl.LinkQuery(raw, from)); err == nil {
							rel.Fragment = ""
							if norm, err := parseWebURL(rel.String()); err == nil {
								out = append(out, norm)
							}
						}
					}
				}
				if !more {
					break
				}
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			tag := strings.ToLower(string(name))
			if skipDepth > 0 && (tag == "script" || tag == "style" || tag == "noscript" || tag == "template") {
				skipDepth--
			}
		}
	}
}

func matchesFilters(urlPath string, inc, exc []*regexp.Regexp) bool {
	if len(inc) > 0 {
		matched := false
		for _, re := range inc {
			if re.MatchString(urlPath) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, re := range exc {
		if re.MatchString(urlPath) {
			return false
		}
	}
	return true
}

// CrawlPages walks same-origin HTML links under startURL's path prefix up to MaxPages, enforcing
// robots.txt, per-origin rate limits and concurrency, include/exclude regexes, and optional rendering.
func (c *Client) CrawlPages(ctx context.Context, startURL string, opts PagesOptions) ([]store.File, error) {
	files, _, err := c.crawlPagesWithStats(ctx, startURL, opts)
	return files, err
}

func (c *Client) crawlPagesWithStats(ctx context.Context, startURL string, opts PagesOptions) ([]store.File, int, error) {
	seed, err := parseWebURL(startURL)
	if err != nil {
		return nil, 0, err
	}
	seed.Fragment = ""
	maxPages := opts.MaxPages
	if maxPages <= 0 {
		maxPages = DefaultMaxPages
	}
	var inc, exc []*regexp.Regexp
	for _, p := range opts.Include {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, 0, failedConfig(ReasonInvalidRequest, fmt.Errorf("include regex %q: %w", p, err))
		}
		inc = append(inc, re)
	}
	for _, p := range opts.Exclude {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, 0, failedConfig(ReasonInvalidRequest, fmt.Errorf("exclude regex %q: %w", p, err))
		}
		exc = append(exc, re)
	}

	seedOrigin := originOf(seed)
	prefix := prefixDir(seed.Path)
	queue := []*url.URL{seed}
	seen := map[string]bool{seed.String(): true}
	byPath := map[string]store.File{}
	maxRawBytes := 0

	for len(queue) > 0 && len(byPath) < maxPages {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		cur := queue[0]
		queue = queue[1:]
		isSeed := cur.String() == seed.String()

		if !isSeed {
			// Check robots.txt before fetching discovered links so disallowed paths are never requested.
			if err := c.checkRobots(ctx, cur); err != nil {
				if ctx.Err() != nil {
					return nil, 0, ctx.Err()
				}
				continue
			}
		}

		var res FetchResult
		if opts.Render {
			res.Body, res.ContentType, res.FinalURL, err = c.FetchRendered(ctx, cur.String(), opts.MaxBytes, opts.BrowserPath)
		} else {
			res, err = c.FetchConditional(ctx, cur.String(), opts.MaxBytes, "", "")
		}
		if err != nil {
			if isSeed {
				return nil, 0, err
			}
			if ctx.Err() != nil {
				return nil, 0, ctx.Err()
			}
			continue
		}

		finalURL, parseErr := parseWebURL(res.FinalURL)
		if parseErr != nil {
			finalURL = cur
		}
		finalURL.Fragment = ""
		if originOf(finalURL) != seedOrigin {
			if isSeed {
				return nil, 0, failed(OutcomeFailedPermanent, ReasonRedirectRefused, 0, fmt.Errorf("%s: redirected outside origin to %s", startURL, res.FinalURL))
			}
			continue
		}
		if isSeed {
			prefix = prefixDir(finalURL.Path)
		} else if !strings.HasPrefix(finalURL.Path, prefix) || !matchesFilters(finalURL.Path, inc, exc) {
			continue
		}

		if len(res.Body) > maxRawBytes {
			maxRawBytes = len(res.Body)
		}
		text, from := res.Text()
		content, mime := ShapeWithBase("page", text, res.ContentType, finalURL.String())
		sp := storePathForURL(finalURL)
		byPath[sp] = store.File{Path: sp, Content: content, MIMEType: mime}

		if ct := res.ContentType; ct == "" || strings.Contains(strings.ToLower(ct), "html") {
			for _, link := range extractHrefs(text, from, finalURL) {
				if originOf(link) != seedOrigin {
					continue
				}
				if !strings.HasPrefix(link.Path, prefix) {
					continue
				}
				if !matchesFilters(link.Path, inc, exc) {
					continue
				}
				key := link.String()
				if seen[key] {
					continue
				}
				seen[key] = true
				queue = append(queue, link)
			}
		}
	}

	if len(byPath) == 0 {
		return nil, 0, fmt.Errorf("%s: no pages fetched", startURL)
	}
	files := make([]store.File, 0, len(byPath))
	for _, f := range byPath {
		files = append(files, f)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, maxRawBytes, nil
}
