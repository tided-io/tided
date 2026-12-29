package fetch

import (
	"strings"
	"unicode"

	"golang.org/x/net/html"
)

// An <aside> holds one of two things: what stands beside the page (a list of topics, an
// advertisement), or a piece of its text (a note, a warning, a footnote, an infobox). The mark is
// the same, so the place decides. asides tells the two apart for one document.
type asides struct {
	part string // the element that marks the page's main part: "main", "article", or "" for none
}

// asidesOf finds what marks the main part of a document: <main> (or role=main), else an <article>
// that is not itself in an <aside>. What a <template> holds marks nothing.
func asidesOf(doc *html.Node) asides {
	part := ""
	var walk func(n *html.Node, inAside bool)
	walk = func(n *html.Node, inAside bool) {
		if n.Type == html.ElementNode {
			switch {
			case n.Data == "template":
				return
			case marksPart(n, "main"):
				part = "main"
			case n.Data == "article" && !inAside && part == "":
				part = "article"
			}
			inAside = inAside || n.Data == "aside"
		}
		for c := n.FirstChild; c != nil && part != "main"; c = c.NextSibling {
			walk(c, inAside)
		}
	}
	walk(doc, false)
	return asides{part: part}
}

// beside reports whether an <aside> stands beside the page and is no part of its text: it lies
// outside the main part. On a page that marks none, it is read unless what is not leftOut of it is
// little more than a list of links.
func (a asides) beside(n *html.Node, leftOut func(*html.Node) bool) bool {
	if a.part == "" {
		return mostlyLinks(n, leftOut)
	}
	for p := n.Parent; p != nil; p = p.Parent {
		if marksPart(p, a.part) {
			return false
		}
	}
	return true
}

func marksPart(n *html.Node, part string) bool {
	if n.Data == part {
		return n.Type == html.ElementNode
	}
	role, _ := attrValue(n, "role")
	return part == "main" && strings.EqualFold(strings.TrimSpace(role), "main")
}

// mostlyLinks reports whether more than three quarters of an element's text, counted in letters
// and digits, is the text of links.
func mostlyLinks(n *html.Node, leftOut func(*html.Node) bool) bool {
	all, linked := 0, 0
	var walk func(n *html.Node, inLink bool)
	walk = func(n *html.Node, inLink bool) {
		switch n.Type {
		case html.TextNode:
			for _, r := range n.Data {
				if unicode.IsLetter(r) || unicode.IsDigit(r) {
					all++
					if inLink {
						linked++
					}
				}
			}
			return
		case html.ElementNode:
			if leftOut(n) {
				return
			}
			if _, has := attrValue(n, "href"); has && n.Data == "a" {
				inLink = true
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, inLink)
		}
	}
	walk(n, false)
	return linked*4 > all*3
}
