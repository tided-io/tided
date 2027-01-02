package fetch

import (
	"bytes"
	"net/url"
	"sort"
	"strings"
	"unicode"

	"golang.org/x/net/html"

	"github.com/tided-io/tided/internal/weburl"
)

type linkEntry struct {
	URL  string
	Text string
}

// Links extracts deduplicated, deterministically sorted hyperlink entries from HTML.
// Relative hrefs are resolved against baseURL (respecting any HTML <base href>).
// Cosmetic page chrome outside <a> elements is ignored so routine layout edits do not
// change the output bytes. Each line has the form "<resolved_url>\t<normalized_text>\n". from is
// the encoding body was converted from, "" when it is as it came.
func Links(body []byte, from, baseURL string) []byte {
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	var base *url.URL
	if strings.TrimSpace(baseURL) != "" {
		if u, err := url.Parse(strings.TrimSpace(baseURL)); err == nil {
			base = u
		}
	}
	if docBase := findBaseHref(doc); docBase != "" {
		if ref, err := url.Parse(docBase); err == nil {
			if base != nil {
				resolved := base.ResolveReference(ref)
				if isWebScheme(resolved.Scheme) && resolved.Host != "" {
					base = resolved
				}
			} else if isWebScheme(ref.Scheme) && ref.Host != "" {
				base = ref
			}
		}
	}

	seen := map[linkEntry]struct{}{}
	var entries []linkEntry

	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch strings.ToLower(n.Data) {
			case "script", "style", "noscript", "template":
				return
			case "a":
				if href, ok := attrValue(n, "href"); ok {
					if resolved, ok := normalizeLinkURL(weburl.LinkQuery(href, from), base); ok {
						text := extractLinkText(n)
						entry := linkEntry{URL: resolved, Text: text}
						if _, exists := seen[entry]; !exists {
							seen[entry] = struct{}{}
							entries = append(entries, entry)
						}
					}
				}
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].URL != entries[j].URL {
			return entries[i].URL < entries[j].URL
		}
		return entries[i].Text < entries[j].Text
	})

	var buf bytes.Buffer
	for _, e := range entries {
		buf.WriteString(e.URL)
		buf.WriteByte('\t')
		buf.WriteString(e.Text)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func findBaseHref(n *html.Node) string {
	if n.Type == html.ElementNode && strings.EqualFold(n.Data, "base") {
		if href, ok := attrValue(n, "href"); ok {
			return strings.TrimSpace(href)
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if href := findBaseHref(c); href != "" {
			return href
		}
	}
	return ""
}

func attrValue(n *html.Node, key string) (string, bool) {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val, true
		}
	}
	return "", false
}

func isWebScheme(scheme string) bool {
	s := strings.ToLower(scheme)
	return s == "http" || s == "https"
}

func normalizeLinkURL(rawHref string, base *url.URL) (string, bool) {
	href := strings.TrimSpace(rawHref)
	if href == "" || strings.HasPrefix(href, "#") {
		return "", false
	}
	ref, err := url.Parse(href)
	if err != nil {
		return "", false
	}
	if ref.Scheme != "" && !isWebScheme(ref.Scheme) {
		return "", false
	}
	var resolved *url.URL
	if base != nil {
		resolved = base.ResolveReference(ref)
	} else {
		cp := *ref
		resolved = &cp
	}
	if resolved.Scheme != "" {
		if !isWebScheme(resolved.Scheme) || resolved.Host == "" {
			return "", false
		}
		resolved.Scheme = strings.ToLower(resolved.Scheme)
		resolved.Host = strings.ToLower(resolved.Host)
	}
	resolved.Fragment = ""
	resolved.RawFragment = ""
	out := resolved.String()
	if out == "" || strings.ContainsAny(out, "\t\r\n") {
		return "", false
	}
	return out, true
}

func extractLinkText(a *html.Node) string {
	var b strings.Builder
	var collect func(*html.Node)
	collect = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch strings.ToLower(n.Data) {
			case "script", "style", "noscript", "template":
				return
			}
		}
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			collect(c)
		}
	}
	collect(a)
	text := normalizeInlineWhitespace(b.String())
	if text != "" {
		return text
	}
	if aria, ok := attrValue(a, "aria-label"); ok {
		if text = normalizeInlineWhitespace(aria); text != "" {
			return text
		}
	}
	if title, ok := attrValue(a, "title"); ok {
		if text = normalizeInlineWhitespace(title); text != "" {
			return text
		}
	}
	return ""
}

func normalizeInlineWhitespace(s string) string {
	var b strings.Builder
	inSpace := true // trims leading whitespace
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		b.WriteRune(r)
		inSpace = false
	}
	return strings.TrimRight(b.String(), " ")
}
