package fetch

import (
	"encoding/xml"
	"fmt"
	"strings"

	"github.com/tided-io/tided/internal/charset"
)

// Feed turns an RSS 2.0 or Atom body in UTF-8 into text: one block per entry, newest first as the
// feed lists them, each with title, link, date and the summary stripped to text.
func Feed(body []byte) ([]byte, error) {
	type atomLink struct {
		Href string `xml:"href,attr"`
		Rel  string `xml:"rel,attr"`
	}
	type atomEntry struct {
		Title   string     `xml:"title"`
		Links   []atomLink `xml:"link"`
		ID      string     `xml:"id"`
		Updated string     `xml:"updated"`
		Summary string     `xml:"summary"`
		Content string     `xml:"content"`
	}
	type atomFeed struct {
		XMLName xml.Name    `xml:"feed"`
		Title   string      `xml:"title"`
		Updated string      `xml:"updated"`
		Entries []atomEntry `xml:"entry"`
	}
	type rssItem struct {
		Title       string `xml:"title"`
		Link        string `xml:"link"`
		PubDate     string `xml:"pubDate"`
		Description string `xml:"description"`
		GUID        string `xml:"guid"`
	}
	type rss struct {
		XMLName xml.Name `xml:"rss"`
		Channel struct {
			Title string    `xml:"title"`
			Items []rssItem `xml:"item"`
		} `xml:"channel"`
	}
	var b strings.Builder
	var a atomFeed
	if err := charset.NewXMLDecoder(body).Decode(&a); err == nil && a.XMLName.Local == "feed" {
		fmt.Fprintf(&b, "feed: %s\nupdated: %s\nentries: %d\n\n", strings.TrimSpace(a.Title), a.Updated, len(a.Entries))
		for i, e := range a.Entries {
			link := ""
			for _, l := range e.Links {
				if l.Rel == "" || l.Rel == "alternate" {
					link = l.Href
					break
				}
			}
			if link == "" && len(e.Links) > 0 {
				link = e.Links[0].Href
			}
			text := e.Summary
			if text == "" {
				text = e.Content
			}
			fmt.Fprintf(&b, "%d. %s\nlink: %s\nid: %s\nupdated: %s\n%s\n\n", i+1, strings.TrimSpace(e.Title), link, e.ID, e.Updated, strings.TrimSpace(HTMLToText(text)))
		}
		return []byte(b.String()), nil
	}
	// RSS 1.0 (RDF): items are children of the rdf:RDF root
	type rdfItem struct {
		Title string `xml:"title"`
		Link  string `xml:"link"`
		Date  string `xml:"date"`
		Desc  string `xml:"description"`
	}
	type rdf struct {
		XMLName xml.Name  `xml:"RDF"`
		Title   string    `xml:"channel>title"`
		Items   []rdfItem `xml:"item"`
	}
	var d rdf
	if err := charset.NewXMLDecoder(body).Decode(&d); err == nil && d.XMLName.Local == "RDF" {
		fmt.Fprintf(&b, "feed: %s\nentries: %d\n\n", strings.TrimSpace(d.Title), len(d.Items))
		for i, it := range d.Items {
			fmt.Fprintf(&b, "%d. %s\nlink: %s\nupdated: %s\n%s\n\n", i+1, strings.TrimSpace(it.Title), it.Link, it.Date, strings.TrimSpace(HTMLToText(it.Desc)))
		}
		return []byte(b.String()), nil
	}
	var r rss
	if err := charset.NewXMLDecoder(body).Decode(&r); err == nil && r.XMLName.Local == "rss" {
		fmt.Fprintf(&b, "feed: %s\nentries: %d\n\n", strings.TrimSpace(r.Channel.Title), len(r.Channel.Items))
		for i, it := range r.Channel.Items {
			fmt.Fprintf(&b, "%d. %s\nlink: %s\nid: %s\nupdated: %s\n%s\n\n", i+1, strings.TrimSpace(it.Title), it.Link, it.GUID, it.PubDate, strings.TrimSpace(HTMLToText(it.Description)))
		}
		return []byte(b.String()), nil
	}
	return nil, fmt.Errorf("not an RSS or Atom document")
}
