package discover

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/html"

	"github.com/tided-io/tided/internal/charset"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/pagecomp"
	"github.com/tided-io/tided/internal/weburl"
)

type htmlAltLink struct {
	URL   string
	Type  string
	Title string
	Kind  string // feed | json | alternate
}

type htmlAnchor struct {
	URL         string
	Label       string
	InMain      bool
	InTable     bool
	Boilerplate bool
	IsNext      bool
}

type htmlDiscoveryMeta struct {
	Title      string
	Canonical  string
	Alternates []htmlAltLink
	NextLinks  []string
	Anchors    []htmlAnchor
}

// extractHTMLDiscoveryMeta reads what a page says about other pages. from is the encoding body was
// converted from, "" when it is as it came.
func extractHTMLDiscoveryMeta(body []byte, from, pageURL string) htmlDiscoveryMeta {
	base, err := url.Parse(pageURL)
	if err != nil {
		return htmlDiscoveryMeta{}
	}
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return htmlDiscoveryMeta{}
	}

	// First pass: honour <base href="..."> if present.
	var findBase func(*html.Node)
	findBase = func(n *html.Node) {
		if n.Type == html.ElementNode && strings.EqualFold(n.Data, "base") {
			for _, a := range n.Attr {
				if strings.EqualFold(a.Key, "href") && strings.TrimSpace(a.Val) != "" {
					if resolved, err := base.Parse(strings.TrimSpace(a.Val)); err == nil {
						base = resolved
					}
					return
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			findBase(c)
		}
	}
	findBase(doc)

	meta := htmlDiscoveryMeta{}
	seenAlt := map[string]bool{}
	seenNext := map[string]bool{}
	seenAnchor := map[string]int{}

	var walk func(*html.Node, bool, bool, bool)
	walk = func(n *html.Node, inMain, inTable, inBoilerplate bool) {
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			switch tag {
			case "script", "style", "template", "svg":
				return
			case "title":
				if meta.Title == "" {
					meta.Title = collapseSpaces(nodeText(n))
				}
				return
			case "main", "article":
				inMain = true
			case "table":
				inTable = true
			case "nav", "footer", "aside":
				inBoilerplate = true
			case "link":
				rel := strings.ToLower(attrVal(n, "rel"))
				href := strings.TrimSpace(attrVal(n, "href"))
				typ := strings.ToLower(strings.TrimSpace(attrVal(n, "type")))
				title := collapseSpaces(attrVal(n, "title"))
				if resolved := resolveHTTP(base, weburl.LinkQuery(href, from)); resolved != "" {
					rels := strings.Fields(rel)
					if hasToken(rels, "canonical") && meta.Canonical == "" {
						meta.Canonical = resolved
					}
					if hasToken(rels, "next") && !seenNext[resolved] {
						seenNext[resolved] = true
						meta.NextLinks = append(meta.NextLinks, resolved)
					}
					if hasToken(rels, "alternate") {
						kind := ""
						lowURL := strings.ToLower(resolved)
						lowTitle := strings.ToLower(title)
						isOEmbed := strings.Contains(typ, "oembed") || strings.Contains(lowURL, "/wp-json/oembed")
						isNonFeedMeta := strings.Contains(typ, "opensearch") || strings.Contains(typ, "rsd+xml") ||
							strings.Contains(typ, "html") || strings.Contains(lowURL, "/wp-json/wp/v2/")
						switch {
						case isOEmbed || isNonFeedMeta:
							kind = ""
						case strings.Contains(typ, "rss") || strings.Contains(typ, "atom") || strings.Contains(typ, "feed+json") || strings.Contains(typ, "rdf+xml"):
							kind = "feed"
						case strings.Contains(typ, "json") && (strings.Contains(lowURL, "feed") || strings.Contains(lowTitle, "feed")):
							kind = "feed"
						case strings.Contains(typ, "xml") && (strings.Contains(lowURL, "feed") || strings.Contains(lowURL, "rss") || strings.Contains(lowURL, "atom") || strings.HasSuffix(lowURL, "/index.xml") || strings.Contains(lowTitle, "feed") || strings.Contains(lowTitle, "rss") || strings.Contains(lowTitle, "atom")):
							kind = "feed"
						}
						if kind != "" && !seenAlt[resolved] {
							seenAlt[resolved] = true
							meta.Alternates = append(meta.Alternates, htmlAltLink{
								URL:   resolved,
								Type:  typ,
								Title: title,
								Kind:  kind,
							})
						}
					}
				}
				return
			case "a":
				href := strings.TrimSpace(attrVal(n, "href"))
				if resolved := resolveHTTP(base, weburl.LinkQuery(href, from)); resolved != "" {
					rel := strings.ToLower(attrVal(n, "rel"))
					isNext := hasToken(strings.Fields(rel), "next")
					label := collapseSpaces(nodeText(n))
					if label == "" {
						label = collapseSpaces(attrVal(n, "aria-label"))
					}
					if label == "" {
						label = collapseSpaces(attrVal(n, "title"))
					}
					if isNext && !seenNext[resolved] {
						seenNext[resolved] = true
						meta.NextLinks = append(meta.NextLinks, resolved)
					}
					if idx, ok := seenAnchor[resolved]; ok {
						// Upgrade context flags if the same URL also appears inside main/table or with a better label.
						if inMain {
							meta.Anchors[idx].InMain = true
						}
						if inTable {
							meta.Anchors[idx].InTable = true
						}
						if !inBoilerplate {
							meta.Anchors[idx].Boilerplate = false
						}
						if isNext {
							meta.Anchors[idx].IsNext = true
						}
						if meta.Anchors[idx].Label == "" && label != "" {
							meta.Anchors[idx].Label = label
						}
					} else {
						seenAnchor[resolved] = len(meta.Anchors)
						meta.Anchors = append(meta.Anchors, htmlAnchor{
							URL:         resolved,
							Label:       label,
							InMain:      inMain,
							InTable:     inTable,
							Boilerplate: inBoilerplate,
							IsNext:      isNext,
						})
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, inMain, inTable, inBoilerplate)
		}
	}
	walk(doc, false, false, false)

	sort.Slice(meta.Alternates, func(i, j int) bool { return meta.Alternates[i].URL < meta.Alternates[j].URL })
	sort.Strings(meta.NextLinks)
	return meta
}

func attrVal(n *html.Node, name string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, name) {
			return a.Val
		}
	}
	return ""
}

func hasToken(tokens []string, want string) bool {
	for _, t := range tokens {
		if t == want {
			return true
		}
	}
	return false
}

func nodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
			b.WriteByte(' ')
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func resolveHTTP(base *url.URL, raw string) string {
	if raw == "" || strings.HasPrefix(raw, "#") {
		return ""
	}
	low := strings.ToLower(raw)
	if strings.HasPrefix(low, "javascript:") || strings.HasPrefix(low, "mailto:") || strings.HasPrefix(low, "tel:") || strings.HasPrefix(low, "data:") {
		return ""
	}
	rel, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	resolved := base.ResolveReference(rel)
	norm, err := normalizeHTTPURL(resolved.String())
	if err != nil {
		return ""
	}
	return norm
}

const maxSitemapDecompressedBytes = 8 << 20 // 8 MiB hard ceiling against gzip bombs

var errSitemapGzipTooLarge = errors.New("gzipped sitemap exceeds decompressed byte limit")

// decompressSitemapIfGzip detects raw gzipped sitemaps (magic 0x1f 0x8b) and inflates them
// under a strict decompressed byte ceiling. Plain or transport-decompressed bodies pass through unchanged.
func decompressSitemapIfGzip(body []byte, maxBytes int) ([]byte, bool, error) {
	if len(body) < 2 || body[0] != 0x1f || body[1] != 0x8b {
		return body, false, nil
	}
	if maxBytes <= 0 || maxBytes > maxSitemapDecompressedBytes {
		maxBytes = maxSitemapDecompressedBytes
	}
	gz, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, true, err
	}
	defer gz.Close()
	out, err := io.ReadAll(io.LimitReader(gz, int64(maxBytes)+1))
	if err != nil {
		return nil, true, err
	}
	if len(out) > maxBytes {
		return nil, true, errSitemapGzipTooLarge
	}
	return out, true, nil
}

type sitemapParsed struct {
	ChildSitemaps     []string
	ChildLastMod      map[string]string
	URLs              []string
	URLTitles         map[string]string
	IsNewsSitemap     bool
	NewsItemCount     int
	LatestPublishedAt time.Time
}

func isCoreSitemapNamespace(space string) bool {
	return space == "" ||
		strings.Contains(space, "sitemaps.org/schemas/sitemap") ||
		strings.Contains(space, "google.com/schemas/sitemap/0.")
}

func isNewsSitemapNamespace(space string) bool {
	return space == "" || strings.Contains(space, "sitemap-news") || space == "news"
}

// parseSitemapXML parses Sitemaps 0.9 <urlset>, <sitemapindex>, and Google News <news:news>
// extension documents with a bounded entry ceiling and strict depth/namespace scoping so nested
// extension elements (such as <image:loc> or <video:title>) never pollute URL or news metadata.
func parseSitemapXML(body []byte, maxEntries int) sitemapParsed {
	if maxEntries <= 0 {
		maxEntries = 2000
	}
	dec := charset.NewXMLDecoder(body)
	res := sitemapParsed{
		ChildLastMod: map[string]string{},
		URLTitles:    map[string]string{},
	}
	seenSM := map[string]bool{}
	seenURL := map[string]bool{}
	seenNewsURL := map[string]bool{}
	depth := 0
	inSitemap := false
	inURL := false
	containerDepth := 0
	inNews := false
	newsDepth := 0
	hasNewsBlock := false
	curSitemapLoc := ""
	curSitemapMod := ""
	curURLLoc := ""
	curNewsTitle := ""
	curNewsPubDate := ""
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
		switch el := tok.(type) {
		case xml.StartElement:
			depth++
			local := strings.ToLower(el.Name.Local)
			space := strings.ToLower(el.Name.Space)
			switch local {
			case "sitemap":
				if !inSitemap && !inURL && isCoreSitemapNamespace(space) {
					inSitemap = true
					containerDepth = depth
					curSitemapLoc = ""
					curSitemapMod = ""
				}
			case "url":
				if !inSitemap && !inURL && isCoreSitemapNamespace(space) {
					inURL = true
					containerDepth = depth
					inNews = false
					newsDepth = 0
					hasNewsBlock = false
					curURLLoc = ""
					curNewsTitle = ""
					curNewsPubDate = ""
				}
			case "news":
				if inURL && !inNews && depth == containerDepth+1 && isNewsSitemapNamespace(space) {
					inNews = true
					newsDepth = depth
					hasNewsBlock = true
				}
			case "loc":
				if (!inSitemap && !inURL) || depth != containerDepth+1 || !isCoreSitemapNamespace(space) {
					continue
				}
				var loc string
				err := dec.DecodeElement(&loc, &el)
				depth-- // DecodeElement consumes the matching EndElement
				if err != nil {
					continue
				}
				norm, err := normalizeHTTPURL(loc)
				if err != nil {
					continue
				}
				if inSitemap {
					curSitemapLoc = norm
					if !seenSM[norm] && len(res.ChildSitemaps) < maxEntries {
						seenSM[norm] = true
						res.ChildSitemaps = append(res.ChildSitemaps, norm)
					}
				} else if inURL {
					curURLLoc = norm
					if !seenURL[norm] && len(res.URLs) < maxEntries {
						seenURL[norm] = true
						res.URLs = append(res.URLs, norm)
					}
				}
			case "lastmod":
				if !inSitemap || depth != containerDepth+1 || !isCoreSitemapNamespace(space) {
					continue
				}
				var lm string
				err := dec.DecodeElement(&lm, &el)
				depth--
				if err != nil {
					continue
				}
				curSitemapMod = strings.TrimSpace(lm)
			case "publication_date":
				if !inNews || depth != newsDepth+1 || !isNewsSitemapNamespace(space) {
					continue
				}
				var pd string
				err := dec.DecodeElement(&pd, &el)
				depth--
				if err != nil {
					continue
				}
				if curNewsPubDate == "" {
					curNewsPubDate = strings.TrimSpace(pd)
				}
			case "title":
				if !inNews || depth != newsDepth+1 || !isNewsSitemapNamespace(space) {
					continue
				}
				var title string
				err := dec.DecodeElement(&title, &el)
				depth--
				if err != nil {
					continue
				}
				if curNewsTitle == "" {
					curNewsTitle = strings.TrimSpace(title)
				}
			}
		case xml.EndElement:
			local := strings.ToLower(el.Name.Local)
			if inSitemap && local == "sitemap" && depth == containerDepth {
				if curSitemapLoc != "" && curSitemapMod != "" && seenSM[curSitemapLoc] {
					res.ChildLastMod[curSitemapLoc] = curSitemapMod
				}
				inSitemap = false
				containerDepth = 0
				curSitemapLoc = ""
				curSitemapMod = ""
			} else if inNews && local == "news" && depth == newsDepth {
				inNews = false
				newsDepth = 0
			} else if inURL && local == "url" && depth == containerDepth {
				if curURLLoc != "" && hasNewsBlock && seenURL[curURLLoc] && !seenNewsURL[curURLLoc] {
					seenNewsURL[curURLLoc] = true
					res.IsNewsSitemap = true
					res.NewsItemCount++
					if curNewsTitle != "" {
						res.URLTitles[curURLLoc] = curNewsTitle
					}
					if ts, ok := parseSitemapLastMod(curNewsPubDate); ok {
						if res.LatestPublishedAt.IsZero() || ts.After(res.LatestPublishedAt) {
							res.LatestPublishedAt = ts
						}
					}
				}
				inURL = false
				containerDepth = 0
				inNews = false
				newsDepth = 0
				hasNewsBlock = false
				curURLLoc = ""
				curNewsTitle = ""
				curNewsPubDate = ""
			}
			if depth > 0 {
				depth--
			}
		}
	}
	sort.Strings(res.ChildSitemaps)
	sort.Strings(res.URLs)
	return res
}

// parseSitemapText parses a strict Sitemaps.org 0.9 plain-text sitemap (one http/https URL per line,
// zero non-URL lines across the entire document). Rejects HTML, XML, JSON, robots.txt, Unicode whitespace,
// overlong lines, and trailing non-URL prose fail-closed.
func parseSitemapText(body []byte, contentType string, maxEntries int) sitemapParsed {
	if maxEntries <= 0 {
		maxEntries = 2000
	}
	lowCT := strings.ToLower(contentType)
	if strings.Contains(lowCT, "html") || strings.Contains(lowCT, "xml") || strings.Contains(lowCT, "json") {
		return sitemapParsed{}
	}
	trimmed := bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF})
	trimmed = bytes.TrimSpace(trimmed)
	if len(trimmed) == 0 || trimmed[0] == '<' || trimmed[0] == '{' || trimmed[0] == '[' {
		return sitemapParsed{}
	}

	res := sitemapParsed{
		ChildLastMod: map[string]string{},
		URLTitles:    map[string]string{},
	}
	seen := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(trimmed))
	sc.Buffer(make([]byte, 0, 8192), 64*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if len(line) > 4096 || strings.IndexFunc(line, unicode.IsSpace) >= 0 {
			return sitemapParsed{}
		}
		low := strings.ToLower(line)
		if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
			return sitemapParsed{}
		}
		norm, err := normalizeHTTPURL(line)
		if err != nil {
			return sitemapParsed{}
		}
		if len(res.URLs) < maxEntries && !seen[norm] {
			seen[norm] = true
			res.URLs = append(res.URLs, norm)
		}
	}
	if sc.Err() != nil || len(res.URLs) == 0 {
		return sitemapParsed{}
	}
	sort.Strings(res.URLs)
	return res
}

// classifyFeedSitemapFormat distinguishes RSS, Atom, and JSON Feed formats declared as sitemaps.
func classifyFeedSitemapFormat(contentType string, body []byte) string {
	lowCT := strings.ToLower(contentType)
	head := strings.ToLower(string(body[:minInt(len(body), 2048)]))
	if strings.Contains(lowCT, "feed+json") ||
		((strings.Contains(lowCT, "json") || strings.HasPrefix(strings.TrimSpace(head), "{")) &&
			(strings.Contains(head, "https://jsonfeed.org/version/") || strings.Contains(head, "http://jsonfeed.org/version/"))) {
		return "json_feed"
	}
	if strings.Contains(lowCT, "atom") || strings.Contains(head, "<feed") || strings.Contains(head, "<atom:feed") {
		return "atom"
	}
	return "rss"
}

// parseFeedSitemapEntries extracts bounded item URLs and titles from RSS, Atom, or JSON Feed sitemaps
// declared in robots.txt Sitemap directives, restricting XML extraction strictly to direct item/entry children.
func parseFeedSitemapEntries(body []byte, format string, maxEntries int) ([]string, map[string]string) {
	if maxEntries <= 0 {
		maxEntries = 2000
	}
	if format == "json_feed" {
		var jf struct {
			Items []struct {
				URL   string `json:"url"`
				Title string `json:"title"`
			} `json:"items"`
		}
		if err := json.Unmarshal(body, &jf); err != nil {
			return nil, map[string]string{}
		}
		seen := map[string]bool{}
		var urls []string
		titles := map[string]string{}
		for _, it := range jf.Items {
			norm, err := normalizeHTTPURL(it.URL)
			if err != nil {
				continue
			}
			if !seen[norm] && len(urls) < maxEntries {
				seen[norm] = true
				urls = append(urls, norm)
				if t := strings.TrimSpace(it.Title); t != "" {
					titles[norm] = t
				}
			}
		}
		sort.Strings(urls)
		return urls, titles
	}

	dec := charset.NewXMLDecoder(body)
	seen := map[string]bool{}
	var urls []string
	titles := map[string]string{}
	depth := 0
	inItem := false
	itemDepth := 0
	curURL := ""
	curTitle := ""
	for {
		tok, err := dec.Token()
		if err == io.EOF || err != nil {
			break
		}
		switch el := tok.(type) {
		case xml.StartElement:
			depth++
			local := strings.ToLower(el.Name.Local)
			switch local {
			case "item", "entry":
				if !inItem {
					inItem = true
					itemDepth = depth
					curURL = ""
					curTitle = ""
				}
			case "title":
				if !inItem || depth != itemDepth+1 {
					continue
				}
				var t string
				err := dec.DecodeElement(&t, &el)
				depth--
				if err == nil && curTitle == "" {
					curTitle = strings.TrimSpace(t)
				}
			case "link":
				if !inItem || depth != itemDepth+1 {
					continue
				}
				href := ""
				rel := ""
				for _, a := range el.Attr {
					switch strings.ToLower(a.Name.Local) {
					case "href":
						href = strings.TrimSpace(a.Value)
					case "rel":
						rel = strings.ToLower(strings.TrimSpace(a.Value))
					}
				}
				if href != "" {
					if rel == "" || rel == "alternate" {
						if norm, err := normalizeHTTPURL(href); err == nil && curURL == "" {
							curURL = norm
						}
					}
					continue
				}
				var raw string
				err := dec.DecodeElement(&raw, &el)
				depth--
				if err == nil {
					if norm, err := normalizeHTTPURL(raw); err == nil && curURL == "" {
						curURL = norm
					}
				}
			}
		case xml.EndElement:
			local := strings.ToLower(el.Name.Local)
			if inItem && (local == "item" || local == "entry") && depth == itemDepth {
				if curURL != "" && !seen[curURL] && len(urls) < maxEntries {
					seen[curURL] = true
					urls = append(urls, curURL)
					if curTitle != "" {
						titles[curURL] = curTitle
					}
				}
				inItem = false
				itemDepth = 0
				curURL = ""
				curTitle = ""
			}
			if depth > 0 {
				depth--
			}
		}
	}
	sort.Strings(urls)
	return urls, titles
}

// detectThinSPA reports whether a page is a script shell that still has to be rendered. Only a
// script that runs can build the page, and the fetch worker's own functions say whether the
// response is an HTML document and whether it has such a script.
func detectThinSPA(contentType string, body []byte, visibleTextBytes, staticLinkCount int) bool {
	if visibleTextBytes >= fetch.ThinShellMaxVisibleBytes || staticLinkCount > fetch.ThinShellMaxLinks {
		return false
	}
	return fetch.IsHTMLDocument(contentType, body) && fetch.CountHTML(body).ScriptCount > 0
}

var reScriptEndpoint = regexp.MustCompile(`(?i)(?:^|['"\x60])((?:https?://[^\s'"\x60<>]+|/[a-z0-9._~/-]+)(?:\.(?:json|xml|rss|atom)|/(?:api|rss|feed|feeds|graphql|v[0-9]+)/[^\s'"\x60<>]*)|/(?:api|rss|feed|feeds|graphql|v[0-9]+)(?:/[^\s'"\x60<>]*)?)(?:['"\x60]|$)`)

// extractAPIHints extracts non-executing static URL/API endpoint literals from pagecomp Scripts.
func extractAPIHints(doc pagecomp.Document, rawBody []byte, pageURL string, allowHost func(string) bool) []APIHint {
	base, err := url.Parse(pageURL)
	if err != nil {
		return nil
	}
	compSpans := make(map[string]*pagecomp.Span, len(doc.Components))
	for _, c := range doc.Components {
		if c.Span != nil {
			compSpans[c.ID] = c.Span
		}
	}

	seen := map[string]bool{}
	var hints []APIHint
	addLiteral := func(raw, via string, sp *pagecomp.Span) {
		cand := strings.TrimSpace(raw)
		if cand == "" || strings.HasPrefix(cand, "//") {
			return
		}
		if !looksLikeEndpointLiteral(cand) {
			return
		}
		resolved := resolveHTTP(base, cand)
		if resolved == "" {
			return
		}
		u, err := url.Parse(resolved)
		if err != nil || !allowHost(u.Host) {
			return
		}
		key := resolved + "\x00" + pageURL
		if seen[key] {
			return
		}
		seen[key] = true
		h := APIHint{
			URL:           resolved,
			SourceURL:     pageURL,
			DiscoveredVia: via,
		}
		if sp != nil {
			h.ByteStart = sp.ByteStart
			h.ByteEnd = sp.ByteEnd
		}
		hints = append(hints, h)
	}

	for _, sc := range doc.Scripts {
		sp := compSpans[sc.ComponentID]
		if sc.StaticSyntax != nil {
			for _, lit := range sc.StaticSyntax.LiteralURLs {
				addLiteral(lit, "static_script_literal", sp)
			}
		}
		if sc.Inline && sp != nil && sp.ByteEnd >= 0 && sp.ByteEnd < len(rawBody) {
			bodyStart := sp.ByteEnd
			rest := rawBody[bodyStart:]
			endRel := indexFold(rest, "</script")
			bodyEnd := len(rawBody)
			if endRel >= 0 {
				bodyEnd = bodyStart + endRel
			}
			if bodyEnd > bodyStart {
				bodySpan := &pagecomp.Span{ByteStart: bodyStart, ByteEnd: bodyEnd}
				slice := string(rawBody[bodyStart:bodyEnd])
				for _, m := range reScriptEndpoint.FindAllStringSubmatch(slice, 32) {
					if len(m) > 1 {
						addLiteral(m[1], "static_script_literal", bodySpan)
					}
				}
			}
		}
	}

	sort.Slice(hints, func(i, j int) bool {
		if hints[i].URL != hints[j].URL {
			return hints[i].URL < hints[j].URL
		}
		return hints[i].SourceURL < hints[j].SourceURL
	})
	return hints
}

func indexFold(haystack []byte, needle string) int {
	low := bytes.ToLower(haystack)
	return bytes.Index(low, []byte(strings.ToLower(needle)))
}

func looksLikeEndpointLiteral(s string) bool {
	low := strings.ToLower(s)
	if strings.HasSuffix(low, ".js") || strings.HasSuffix(low, ".css") || strings.HasSuffix(low, ".png") ||
		strings.HasSuffix(low, ".jpg") || strings.HasSuffix(low, ".svg") || strings.HasSuffix(low, ".woff2") ||
		strings.HasSuffix(low, ".ico") {
		return false
	}
	if strings.Contains(low, "/api/") || strings.HasPrefix(low, "/api") ||
		strings.Contains(low, "/graphql") || strings.Contains(low, "/rss/") ||
		strings.Contains(low, "/feed") || strings.Contains(low, "/sitemap") ||
		strings.HasSuffix(low, ".json") || strings.HasSuffix(low, ".xml") ||
		strings.HasSuffix(low, ".rss") || strings.HasSuffix(low, ".atom") {
		return true
	}
	return false
}

// scoreRelocation deterministically scores how likely candidateURL is the relocated target of oldURL.
func scoreRelocation(oldURL, candidateURL, anchorLabel, via string) (int, []string) {
	ou, err1 := url.Parse(oldURL)
	cu, err2 := url.Parse(candidateURL)
	if err1 != nil || err2 != nil || candidateURL == oldURL {
		return 0, nil
	}

	oldBase := path.Base(strings.TrimSuffix(ou.Path, "/"))
	candBase := path.Base(strings.TrimSuffix(cu.Path, "/"))
	oldStem := stripKnownExt(oldBase)
	candStem := stripKnownExt(candBase)
	oldExt := strings.ToLower(path.Ext(oldBase))
	candExt := strings.ToLower(path.Ext(candBase))
	oldDir := path.Dir(ou.Path)
	candDir := path.Dir(cu.Path)

	score := 0
	var signals []string

	if oldStem != "" && strings.EqualFold(oldStem, candStem) {
		score += 55
		signals = append(signals, "basename_stem_match")
	} else {
		oldToks := splitSlugTokens(oldStem)
		candToks := splitSlugTokens(candStem)
		if overlap := tokenOverlap(oldToks, candToks); overlap > 0 {
			score += 20 + overlap*10
			signals = append(signals, "stem_token_overlap")
		}
	}

	oldPathToks := splitSlugTokens(strings.Trim(ou.Path, "/"))
	candPathToks := splitSlugTokens(strings.Trim(cu.Path, "/"))
	if overlap := tokenOverlap(oldPathToks, candPathToks); overlap > 0 {
		score += minInt(25, overlap*8)
		signals = append(signals, "path_token_overlap")
	}

	if oldDir != "/" && (candDir == oldDir || strings.HasPrefix(cu.Path, strings.TrimSuffix(oldDir, "/")+"/")) {
		score += 15
		signals = append(signals, "parent_prefix_match")
	}

	if isHTMLFamilyExt(oldExt) && isHTMLFamilyExt(candExt) {
		score += 10
		signals = append(signals, "html_family_match")
	} else if oldExt != "" && oldExt == candExt {
		score += 10
		signals = append(signals, "exact_ext_match")
	}

	if anchorLabel != "" {
		lblToks := splitSlugTokens(anchorLabel)
		if overlap := tokenOverlap(oldPathToks, lblToks); overlap > 0 {
			score += minInt(15, overlap*7)
			signals = append(signals, "anchor_label_match")
		}
	}

	switch via {
	case "sitemap":
		score += 8
		signals = append(signals, "in_sitemap")
	case "parent_index":
		score += 6
		signals = append(signals, "parent_index_link")
	case "error_page_link":
		score += 6
		signals = append(signals, "error_page_link")
	case "link_alternate":
		score += 5
		signals = append(signals, "alternate_feed")
	case "legacy_ext_probe":
		score += 4
		signals = append(signals, "legacy_ext_probe")
	}

	if score > 99 {
		score = 99 // Reserve 100 for verified HTTP 301/308 permanent redirects.
	}
	return score, signals
}

func stripKnownExt(name string) string {
	ext := path.Ext(name)
	if ext == "" {
		return strings.ToLower(name)
	}
	return strings.ToLower(strings.TrimSuffix(name, ext))
}

func isHTMLFamilyExt(ext string) bool {
	switch strings.ToLower(ext) {
	case "", ".html", ".htm", ".shtml", ".xhtml", ".php", ".asp", ".aspx":
		return true
	default:
		return false
	}
}

func splitSlugTokens(s string) map[string]bool {
	out := map[string]bool{}
	var cur strings.Builder
	flush := func() {
		if cur.Len() >= 2 {
			tok := cur.String()
			switch tok {
			case "html", "htm", "shtml", "index", "www", "http", "https":
			default:
				out[tok] = true
			}
		}
		cur.Reset()
	}
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func tokenOverlap(a, b map[string]bool) int {
	n := 0
	for k := range a {
		if b[k] {
			n++
		}
	}
	return n
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
