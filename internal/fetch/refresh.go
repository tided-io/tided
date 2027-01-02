package fetch

import (
	"bytes"
	"context"
	"math"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/html"

	"github.com/tided-io/tided/internal/weburl"
)

type ctxInstantRefreshKey struct{}

// withInstantRefresh makes every fetch issued under ctx follow an instant HTML refresh as one
// more redirect hop. A fetch that keeps the response itself (shape=raw, capture=package, the
// redirect_trace tool) leaves it unset and keeps the document the address returned.
func withInstantRefresh(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxInstantRefreshKey{}, true)
}

func followsInstantRefresh(ctx context.Context) bool {
	on, _ := ctx.Value(ctxInstantRefreshKey{}).(bool)
	return on
}

func asciiSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\f' || b == '\r'
}

func asciiDigit(b byte) bool { return b >= '0' && b <= '9' }

// refreshDirective reads the content of a <meta http-equiv="refresh"> the way the HTML
// standard's refresh steps do. ok is false for a value a browser ignores. target is empty for a
// reload of the same document.
func refreshDirective(content string) (delay int, target string, ok bool) {
	i, n := 0, len(content)
	skipSpace := func() {
		for i < n && asciiSpace(content[i]) {
			i++
		}
	}
	skipSpace()
	start := i
	for i < n && asciiDigit(content[i]) {
		i++
	}
	if digits := content[start:i]; digits == "" {
		if i >= n || content[i] != '.' {
			return 0, "", false
		}
	} else if v, err := strconv.Atoi(digits); err == nil {
		delay = v
	} else {
		delay = math.MaxInt32 // more digits than fit: a refresh that never comes due
	}
	for i < n && (asciiDigit(content[i]) || content[i] == '.') {
		i++
	}
	if i < n {
		if c := content[i]; c != ';' && c != ',' && !asciiSpace(c) {
			return 0, "", false
		}
		skipSpace()
		if i < n && (content[i] == ';' || content[i] == ',') {
			i++
		}
		skipSpace()
	}
	if i >= n {
		return delay, "", true
	}
	// The address is everything that is left, after an optional `url=` and optional quotes. A
	// value that starts like `url` and is not `url=` is an address as it stands.
	target = content[i:]
	quoteAt := -1
	if content[i] != 'u' && content[i] != 'U' {
		quoteAt = i
	} else if j := i + 1; j+1 < n && (content[j] == 'r' || content[j] == 'R') && (content[j+1] == 'l' || content[j+1] == 'L') {
		j += 2
		for j < n && asciiSpace(content[j]) {
			j++
		}
		if j < n && content[j] == '=' {
			j++
			for j < n && asciiSpace(content[j]) {
				j++
			}
			quoteAt = j
		}
	}
	if quoteAt >= 0 {
		target = content[quoteAt:]
		if target != "" && (target[0] == '\'' || target[0] == '"') {
			quote := target[0]
			target = target[1:]
			if k := strings.IndexByte(target, quote); k >= 0 {
				target = target[:k]
			}
		}
	}
	return delay, target, true
}

// mayDeclareRefresh reports whether body can hold a refresh declaration at all. The attribute
// name has to be spelled out in the source for a parser to find it, so a body without it is not
// parsed.
func mayDeclareRefresh(body []byte) bool {
	const name = "http-equiv"
	for i := 0; ; {
		k := bytes.IndexByte(body[i:], '-')
		if k < 0 {
			return false
		}
		dash := i + k
		if dash >= 4 && dash+6 <= len(body) && bytes.EqualFold(body[dash-4:dash+6], []byte(name)) {
			return true
		}
		i = dash + 1
	}
}

// instantRefreshTarget returns the address an HTML document sends its reader to at once: the
// target of its refresh declaration, when the delay is zero and the target is another document. A
// browser acts on the first declaration it can read and ignores later ones, so only that one is
// considered. A declaration inside <noscript> is for readers without scripts and is not one, and
// neither is one inside <template>, whose content is not part of the document.
func instantRefreshTarget(body []byte, from string, docURL *url.URL) (string, bool) {
	if !mayDeclareRefresh(body) {
		return "", false
	}
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return "", false
	}
	// The base address is that of the first <base href> before the declaration: a browser
	// resolves the target as it reads the declaration, and what follows comes too late for it.
	base, baseSet := docURL, false
	delay := 0
	var next *url.URL // the target of the declaration that counts
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Namespace == "" {
			switch n.Data {
			case "template":
				return
			case "base":
				if href, ok := attrValue(n, "href"); ok && !baseSet {
					base, baseSet = baseAddress(docURL, href), true
				}
			case "meta":
				if equiv, _ := attrValue(n, "http-equiv"); strings.EqualFold(equiv, "refresh") {
					content, _ := attrValue(n, "content")
					if d, target, ok := refreshDirective(content); ok {
						delay, next = d, refreshAddress(base, docURL, weburl.LinkQuery(target, from))
					}
				}
			}
		}
		for c := n.FirstChild; c != nil && next == nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	if next == nil || delay > 0 || !isWebScheme(next.Scheme) || next.Host == "" || sameDocument(docURL, next) {
		return "", false
	}
	return next.String(), true
}

// parseReference reads an address a page names. A browser takes a backslash in front of the query
// for a slash. One the keeper's own reader does not take, such as a "%" that starts no escape, is
// an error.
func parseReference(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	end := strings.IndexAny(raw, "?#")
	if end < 0 {
		end = len(raw)
	}
	return url.Parse(strings.ReplaceAll(raw[:end], `\`, "/") + raw[end:])
}

// baseAddress resolves the href of a <base> element. One that is no address, or whose scheme
// cannot be a base, leaves the document's own.
func baseAddress(docURL *url.URL, href string) *url.URL {
	ref, err := parseReference(href)
	if err != nil {
		return docURL
	}
	base := docURL.ResolveReference(ref)
	if base.Scheme == "data" || base.Scheme == "javascript" {
		return docURL
	}
	return base
}

// refreshAddress resolves the target of a refresh declaration, or returns nil for one a browser
// passes over to read the next: an address that does not parse, or a script. No target at all
// is a reload of the document.
func refreshAddress(base, docURL *url.URL, target string) *url.URL {
	if strings.TrimSpace(target) == "" {
		return docURL
	}
	ref, err := parseReference(target)
	if err != nil {
		return nil
	}
	next := base.ResolveReference(ref)
	if next.Scheme == "javascript" {
		return nil
	}
	return next
}

// sameDocument reports whether two addresses name one document, however they are spelled: a
// refresh from one to the other is a reload and not a redirect.
func sameDocument(a, b *url.URL) bool {
	x, errX := weburl.Parse(a.String())
	y, errY := weburl.Parse(b.String())
	if errX != nil || errY != nil {
		return false
	}
	x.Fragment, y.Fragment = "", ""
	x.RawFragment, y.RawFragment = "", ""
	return x.String() == y.String()
}
