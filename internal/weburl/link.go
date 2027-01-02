package weburl

import (
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/htmlindex"
)

// LinkQuery returns a link of a page as a browser asks for it. Letters outside ASCII are sent in
// UTF-8 when they stand in the path, and in the encoding of the page when they stand in the query.
// from is the name of the encoding the page was converted from (charset.ToUTF8), "" for UTF-8.
func LinkQuery(link, from string) string {
	address, fragment, hasFragment := strings.Cut(link, "#")
	path, query, hasQuery := strings.Cut(address, "?")
	if !hasQuery || from == "" || strings.HasPrefix(from, "utf-") {
		return link
	}
	enc, err := htmlindex.Get(from)
	if err != nil {
		return link
	}
	var b strings.Builder
	b.WriteString(path + "?")
	for _, r := range query {
		if r < utf8.RuneSelf {
			b.WriteRune(r)
			continue
		}
		letter, err := enc.NewEncoder().String(string(r))
		if err != nil {
			// It can only come from an entity, and as one a browser sends a letter the encoding lacks.
			letter = "&#" + strconv.Itoa(int(r)) + ";"
		}
		b.WriteString(url.QueryEscape(letter))
	}
	if hasFragment {
		b.WriteString("#" + fragment)
	}
	return b.String()
}
