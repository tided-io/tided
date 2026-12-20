package discover

import (
	"bytes"
	"encoding/xml"
	"io"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/net/html"

	"github.com/tided-io/tided/internal/pagecomp"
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
	Title       string
	Canonical   string
	Alternates  []htmlAltLink
	NextLinks   []string
	Anchors     []htmlAnchor
	HasRootNode bool
}

func extractHTMLDiscoveryMeta(body []byte, pageURL string) htmlDiscoveryMeta {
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
			case "div", "app-root":
				if tag == "app-root" {
					meta.HasRootNode = true
				}
				for _, a := range n.Attr {
					if strings.EqualFold(a.Key, "id") {
						id := strings.ToLower(strings.TrimSpace(a.Val))
						if id == "root" || id == "app" || id == "__next" || id == "__nuxt" {
							meta.HasRootNode = true
						}
					}
				}
			case "link":
				rel := strings.ToLower(attrVal(n, "rel"))
				href := strings.TrimSpace(attrVal(n, "href"))
				typ := strings.ToLower(strings.TrimSpace(attrVal(n, "type")))
				title := collapseSpaces(attrVal(n, "title"))
				if resolved := resolveHTTP(base, href); resolved != "" {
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
				if resolved := resolveHTTP(base, href); resolved != "" {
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

type sitemapParsed struct {
	ChildSitemaps []string
	ChildLastMod  map[string]string
	URLs          []string
}

// parseSitemapXML parses Sitemaps 0.9 <urlset> and <sitemapindex> documents with a bounded entry ceiling.
func parseSitemapXML(body []byte, maxEntries int) sitemapParsed {
	if maxEntries <= 0 {
		maxEntries = 2000
	}
	dec := xml.NewDecoder(bytes.NewReader(body))
	res := sitemapParsed{ChildLastMod: map[string]string{}}
	seenSM := map[string]bool{}
	seenURL := map[string]bool{}
	inSitemap := false
	inURL := false
	curSitemapLoc := ""
	curSitemapMod := ""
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
			local := strings.ToLower(el.Name.Local)
			switch local {
			case "sitemap":
				inSitemap = true
				curSitemapLoc = ""
				curSitemapMod = ""
			case "url":
				inURL = true
			case "loc":
				if !inSitemap && !inURL {
					continue
				}
				var loc string
				if err := dec.DecodeElement(&loc, &el); err != nil {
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
					if !seenURL[norm] && len(res.URLs) < maxEntries {
						seenURL[norm] = true
						res.URLs = append(res.URLs, norm)
					}
				}
			case "lastmod":
				if !inSitemap {
					continue
				}
				var lm string
				if err := dec.DecodeElement(&lm, &el); err != nil {
					continue
				}
				curSitemapMod = strings.TrimSpace(lm)
			}
		case xml.EndElement:
			switch strings.ToLower(el.Name.Local) {
			case "sitemap":
				if curSitemapLoc != "" && curSitemapMod != "" && seenSM[curSitemapLoc] {
					res.ChildLastMod[curSitemapLoc] = curSitemapMod
				}
				inSitemap = false
				curSitemapLoc = ""
				curSitemapMod = ""
			case "url":
				inURL = false
			}
		}
	}
	sort.Strings(res.ChildSitemaps)
	sort.Strings(res.URLs)
	return res
}

func detectThinSPA(doc pagecomp.Document, meta htmlDiscoveryMeta, visibleTextBytes, staticLinkCount int) bool {
	if visibleTextBytes >= 400 || staticLinkCount > 2 {
		return false
	}
	if len(doc.Scripts) > 0 || meta.HasRootNode {
		return true
	}
	return false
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
