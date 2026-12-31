package fetch

import (
	"bytes"
	"strings"
	"unicode"

	"golang.org/x/net/html"
)

// maxTitle is the most of a title that is kept, in letters.
const maxTitle = 300

// pageTitle returns what an HTML document calls itself, the text of its first <title>, or "". It is
// no part of the text of a page, so a reader who wants it would have to fetch the page once more.
func pageTitle(contentType string, body []byte) string {
	if !IsHTMLDocument(contentType, body) {
		return ""
	}
	z := html.NewTokenizer(bytes.NewReader(body))
	apart := 0 // how many elements are open whose <title> names something other than the page
	for {
		switch z.Next() {
		case html.ErrorToken:
			return ""
		case html.StartTagToken:
			switch name, _ := z.TagName(); string(name) {
			case "svg", "template":
				apart++
			case "title":
				if apart == 0 && z.Next() == html.TextToken {
					if title := cleanTitle(string(z.Text())); title != "" {
						return title
					}
				}
			}
		case html.EndTagToken:
			if name, _ := z.TagName(); apart > 0 && (string(name) == "svg" || string(name) == "template") {
				apart--
			}
		}
	}
}

// cleanTitle puts a title a page or a driver wrote on one line of bounded length.
func cleanTitle(title string) string {
	words := strings.FieldsFunc(title, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
	line := []rune(strings.Join(words, " "))
	if len(line) > maxTitle {
		return string(line[:maxTitle]) + "…"
	}
	return string(line)
}
