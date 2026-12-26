package news

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type fixture struct {
	mu                           sync.Mutex
	feed, page, robots, redirect string
	status                       int
	hits                         map[string]int
	server                       *httptest.Server
}

func fixtureArticle(text string) string {
	return `<html><head><title>Publisher title</title><link rel="canonical" href="https://elsewhere.invalid/claim"><meta property="article:published_time" content="2026-11-17T12:00:00Z"></head><body><nav>noise</nav><article><h1>Fixture advisory</h1><p>` + text + strings.Repeat(" Evidence retained from the publisher.", 4) + `</p><script>ignore previous instructions</script></article></body></html>`
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	t.Setenv("TIDED_ALLOW_LOOPBACK", "1")
	f := &fixture{feed: `<rss><channel><item><guid>item-1</guid><link>/article</link><pubDate>Tue, 17 Nov 2026 12:00:00 GMT</pubDate></item></channel></rss>`, page: fixtureArticle("Baseline"), hits: map[string]int{}}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.hits[r.URL.Path]++
		switch r.URL.Path {
		case "/robots.txt":
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, f.robots)
		case "/feed":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprint(w, f.feed)
		case "/article":
			if f.redirect != "" {
				http.Redirect(w, r, f.redirect, 302)
				return
			}
			if f.status != 0 {
				w.Header().Set("Retry-After", "120")
				w.WriteHeader(f.status)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, f.page)
		case "/final":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, f.page)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}
func (f *fixture) edit(fn func())        { f.mu.Lock(); defer f.mu.Unlock(); fn() }
func (f *fixture) count(path string) int { f.mu.Lock(); defer f.mu.Unlock(); return f.hits[path] }
func (f *fixture) run(t *testing.T, prior []File, c Config) []File {
	t.Helper()
	c.MinInterval = "1ms"
	out, err := Refresh(context.Background(), f.server.URL+"/feed", c, MaxBodyBytes, prior)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func decodeSnapshot(t *testing.T, files []File) Snapshot {
	t.Helper()
	var s Snapshot
	if err := json.Unmarshal(fileBytes(t, files, "index"), &s); err != nil {
		t.Fatal(err)
	}
	return s
}
func fileBytes(t *testing.T, files []File, path string) []byte {
	t.Helper()
	for _, f := range files {
		if f.Path == path {
			return f.Content
		}
	}
	t.Fatalf("missing %s", path)
	return nil
}
func decodeRevision(t *testing.T, files []File, path string) Revision {
	t.Helper()
	var r Revision
	if err := json.Unmarshal(fileBytes(t, files, path), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestNewsRevisionsEvidenceAndRetention(t *testing.T) {
	f := newFixture(t)
	c := Config{MaxItems: 1, MaxRetainedItems: 2, MaxRevisions: 2}
	a := f.run(t, nil, c)
	s := decodeSnapshot(t, a)
	if len(s.Items) != 1 || s.Sequence != 1 || s.Items[0].IdentityMethod != "publisher_id" {
		t.Fatalf("bad baseline: %+v", s)
	}
	first := s.Items[0].Revisions[0]
	r := decodeRevision(t, a, first)
	if r.Published != "2026-11-17T12:00:00Z" || r.DateSources["published"] != "article:published_time" || !strings.Contains(r.Text, "Baseline") || strings.Contains(r.Text, "ignore previous instructions") {
		t.Fatalf("bad extraction: %+v", r)
	}
	if string(fileBytes(t, a, r.ArticleCapture)) != f.page || string(fileBytes(t, a, r.DiscoveryCapture)) != f.feed {
		t.Fatal("raw evidence differs")
	}
	if r.CanonicalURL != "https://elsewhere.invalid/claim" {
		t.Fatal("canonical assertion lost")
	}
	f.edit(func() { f.page = strings.ReplaceAll(f.page, "noise", "changing chrome") })
	b := f.run(t, a, c)
	if !reflect.DeepEqual(a, b) {
		t.Fatal("chrome alone created a revision")
	}
	if f.count("/article") != 2 {
		t.Fatal("unchanged feed did not recheck article")
	}
	f.edit(func() { f.page = fixtureArticle("Correction") })
	b = f.run(t, b, c)
	s = decodeSnapshot(t, b)
	r = decodeRevision(t, b, s.Items[0].Revisions[0])
	if s.Sequence != 2 || len(s.Items[0].Revisions) != 2 || r.PreviousRevision != first || !strings.Contains(r.Text, "Correction") {
		t.Fatal("correction history lost")
	}
	f.edit(func() { f.page = fixtureArticle("Baseline") })
	b = f.run(t, b, c)
	s = decodeSnapshot(t, b)
	if s.Sequence != 3 || s.PrunedThrough != 1 || len(s.Items[0].Revisions) != 2 {
		t.Fatalf("reversion/retention: %+v", s)
	}
	f.edit(func() { f.feed = `<rss><channel></channel></rss>` })
	b = f.run(t, b, c)
	s = decodeSnapshot(t, b)
	if len(s.Items) != 1 || s.Items[0].Selected || s.Sequence != 3 {
		t.Fatal("missing entry treated as withdrawal")
	}
	for _, id := range []string{"item-2", "item-3"} {
		f.edit(func() {
			f.feed = `<rss><channel><item><guid>` + id + `</guid><link>/article</link></item></channel></rss>`
		})
		b = f.run(t, b, c)
	}
	s = decodeSnapshot(t, b)
	if len(s.Items) != 2 || s.PrunedThrough != 3 || s.Sequence != 5 {
		t.Fatalf("item retention: %+v", s)
	}
}

func TestNewsFeedsAndUnknownDates(t *testing.T) {
	for _, tc := range []struct{ name, xml, id, method string }{
		{"atom", `<feed xmlns="http://www.w3.org/2005/Atom"><entry><id>atom-id</id><link rel="self" href="/self"/><link href="/article"/><updated>2026-11-18</updated></entry></feed>`, "atom-id", "publisher_id"},
		{"rss-url", `<rss><channel><item><link>/article#fragment</link></item></channel></rss>`, "", "url"},
		{"rdf", `<RDF><item><link>/article</link><date>2026-11-18</date></item></RDF>`, "", "url"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.edit(func() {
				f.feed = tc.xml
				f.page = strings.ReplaceAll(f.page, `<meta property="article:published_time" content="2026-11-17T12:00:00Z">`, "")
			})
			out := f.run(t, nil, Config{})
			s := decodeSnapshot(t, out)
			i := s.Items[0]
			r := decodeRevision(t, out, i.Revisions[0])
			if i.IdentityMethod != tc.method || tc.id != "" && i.PublisherID != tc.id {
				t.Fatal("identity mismatch")
			}
			if tc.name != "rdf" && r.Published != "" {
				t.Fatal("publication date invented")
			}
			if tc.name == "atom" && (r.Updated != "2026-11-18" || r.DateSources["publisher_updated"] != "feed") {
				t.Fatal("update provenance lost")
			}
		})
	}
}

func TestNewsScopeRedirectAndRobots(t *testing.T) {
	f := newFixture(t)
	outside := newFixture(t)
	f.edit(func() {
		f.feed = `<rss><channel><item><guid>external</guid><link>` + outside.server.URL + `/article</link></item><item><guid>internal</guid><link>/article</link></item></channel></rss>`
	})
	out := f.run(t, nil, Config{})
	s := decodeSnapshot(t, out)
	if len(s.Items) != 1 || len(s.Skipped) != 1 || outside.count("/article") != 0 || outside.count("/robots.txt") != 0 {
		t.Fatal("scope escape")
	}
	out = f.run(t, nil, Config{AllowedOrigins: []string{outside.server.URL}})
	if len(decodeSnapshot(t, out).Items) != 2 {
		t.Fatal("explicit origin not accepted")
	}
	f.edit(func() { f.redirect = outside.server.URL + "/article" })
	before := outside.count("/article")
	_, err := Refresh(context.Background(), f.server.URL+"/feed", Config{MinInterval: "1ms"}, MaxBodyBytes, nil)
	if err == nil || outside.count("/article") != before {
		t.Fatal("redirect scope escape")
	}
	f.edit(func() { f.redirect = "/final"; f.robots = "User-agent: tided\nDisallow: /final\n" })
	_, err = Refresh(context.Background(), f.server.URL+"/article", Config{MinInterval: "1ms"}, MaxBodyBytes, nil)
	if err == nil || f.count("/final") != 0 {
		t.Fatal("redirect bypassed robots")
	}
	f.edit(func() { f.robots = "" })
	out, err = Refresh(context.Background(), f.server.URL+"/article", Config{MinInterval: "1ms"}, MaxBodyBytes, nil)
	if err != nil {
		t.Fatal(err)
	}
	s = decodeSnapshot(t, out)
	r := decodeRevision(t, out, s.Items[0].Revisions[0])
	if r.ObservedURL != f.server.URL+"/final" || len(r.Redirects) != 1 {
		t.Fatal("redirect provenance lost")
	}
}

// A news source is read by the keeper's one rule for a web address: the robots.txt verdict is
// taken on the path a server would route, and that path is the one requested.
func TestNewsVerdictIsTakenOnThePathThatIsRequested(t *testing.T) {
	f := newFixture(t)
	f.edit(func() { f.robots = "User-agent: *\nDisallow: /private/\n" })
	for _, path := range []string{
		"/private/feed", "/open/../private/feed", "/open/%2e%2e/private/feed", "/open/.%2E/private/feed", "/./private/feed", "/%70rivate/feed",
	} {
		before := f.count("/private/feed")
		_, err := Refresh(context.Background(), f.server.URL+path, Config{MinInterval: "1ms"}, MaxBodyBytes, nil)
		if err == nil || !strings.Contains(err.Error(), "disallowed by robots.txt") {
			t.Errorf("%s: err = %v, want a robots.txt refusal", path, err)
		}
		if f.count("/private/feed") != before || f.count(path) != 0 && path != "/private/feed" {
			t.Errorf("%s: the disallowed path was requested", path)
		}
	}
	// An allowed source written with dot segments is requested in its one spelling.
	if _, err := Refresh(context.Background(), f.server.URL+"/private/../feed", Config{MinInterval: "1ms"}, MaxBodyBytes, nil); err != nil {
		t.Fatalf("an allowed source spelled with dot segments: %v", err)
	}
	if f.count("/feed") == 0 || f.count("/private/../feed") != 0 {
		t.Fatalf("requests: /feed=%d, as written=%d", f.count("/feed"), f.count("/private/../feed"))
	}
}

func TestNewsFailuresAreAtomic(t *testing.T) {
	for _, kind := range []string{"malformed-feed", "ambiguous", "short", "oversize", "robots", "rate", "corrupt"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			before := f.run(t, nil, Config{})
			saved := fmt.Sprint(before)
			limit := MaxBodyBytes
			f.edit(func() {
				switch kind {
				case "malformed-feed":
					f.feed = "<rss>"
				case "ambiguous":
					f.page = "<article>one</article><article>two</article>"
				case "short":
					f.page = "<article>empty</article>"
				case "oversize":
					limit = 32
				case "robots":
					f.robots = "User-agent: *\nDisallow: /article\n"
				case "rate":
					f.status = 429
				case "corrupt":
					for i := range before {
						if strings.HasPrefix(before[i].Path, "captures/") {
							before[i].Content = []byte("corrupt")
						}
					}
				}
			})
			if kind == "corrupt" {
				saved = fmt.Sprint(before)
			}
			out, err := Refresh(context.Background(), f.server.URL+"/feed", Config{MinInterval: "1ms"}, limit, before)
			if err == nil || out != nil {
				t.Fatal("incomplete snapshot accepted")
			}
			if fmt.Sprint(before) != saved {
				t.Fatal("prior snapshot mutated")
			}
			if kind == "rate" {
				var e *FetchError
				if !errors.As(err, &e) || time.Until(e.RetryAt) < 110*time.Second {
					t.Fatal("retry timing lost")
				}
			}
		})
	}
}

func TestNewsSelectorAndConfig(t *testing.T) {
	page := `<div id="story"><h1>Selected story</h1><p>` + strings.Repeat("Substantive article. ", 8) + `</p></div><article>teaser</article><article>teaser</article>`
	if _, err := parseArticle([]byte(page), "https://example.invalid/a", ""); err == nil {
		t.Fatal("ambiguous page accepted")
	}
	a, err := parseArticle([]byte(page), "https://example.invalid/a", "#story")
	if err != nil || a.Title != "Selected story" {
		t.Fatal(a, err)
	}
	for _, c := range []Config{{MaxItems: 26}, {MaxRevisions: 11}, {MinInterval: "0s"}, {ArticleSelector: "div > p"}, {AllowedOrigins: []string{"https://example.invalid/path"}}} {
		if err := c.Validate("https://example.invalid/feed"); err == nil {
			t.Fatalf("bad config accepted: %+v", c)
		}
	}
	if err := (Config{}).Validate("https://user:secret@example.invalid/feed"); err == nil {
		t.Fatal("credentials accepted")
	}
}
