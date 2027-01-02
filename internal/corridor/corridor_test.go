package corridor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/store"
)

func TestCorridorHeadersSitemapFeedAndHubInvalidation(t *testing.T) {
	if os.Getenv("TIDED_CI_SKIP_LOOPBACK") == "1" {
		t.Skip("requires loopback HTTP")
	}
	t.Setenv("TIDED_HOME", t.TempDir())
	t.Setenv("TIDED_ALLOW_LOOPBACK", "1")

	var etag atomic.Value
	etag.Store(`"v1"`)
	var smLastMod atomic.Value
	smLastMod.Store("2020-01-01T00:00:00Z")
	var hubVer atomic.Int32
	hubVer.Store(1)
	var feedDate atomic.Value
	feedDate.Store("Mon, 01 Jan 2020 00:00:00 GMT")

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/robots.txt":
			_, _ = w.Write([]byte("User-agent: *\nAllow: /\nSitemap: " + srv.URL + "/sitemap.xml\n"))
		case "/doc":
			cur := etag.Load().(string)
			if r.Header.Get("If-None-Match") == cur {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", cur)
			w.Header().Set("Content-Type", "text/html")
			if r.Method != http.MethodHead {
				_, _ = w.Write([]byte("<html><body>doc</body></html>"))
			}
		case "/sitemap.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>` + srv.URL + `/doc</loc><lastmod>` + smLastMod.Load().(string) + `</lastmod></url></urlset>`))
		case "/feed.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>F</title><item><link>` + srv.URL + `/doc</link><pubDate>` + feedDate.Load().(string) + `</pubDate></item></channel></rss>`))
		case "/hub":
			w.Header().Set("Content-Type", "text/html")
			if hubVer.Load() == 1 {
				_, _ = w.Write([]byte(`<html><body><a href="/doc">Doc</a></body></html>`))
			} else {
				_, _ = w.Write([]byte(`<html><body><a href="/doc">Doc</a><a href="/doc-v2">New Release</a></body></html>`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	m := store.Module{Project: "cor", Name: "doc", Source: srv.URL + "/doc", Schedule: "24h", Shape: "page"}
	if err := store.Add(m); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutFilesWithValidators("cor", "doc", []store.File{{Path: store.Path, Content: []byte("v1"), MIMEType: "text/plain"}}, `"v1"`, ""); err != nil {
		t.Fatal(err)
	}
	st := store.GetState("cor", "doc")
	c := fetch.NewClient()
	c.MinInterval = 0

	// 1. Headers: 304 -> not changed; ETag bump -> causally invalidated & immediately due!
	res, err := CheckModule(context.Background(), m, st, Options{Detector: DetectorHeaders, Client: c})
	if err != nil || res.Changed || res.Invalidated {
		t.Fatalf("expected 304 unchanged, got (%+v, %v)", res, err)
	}
	etag.Store(`"v2"`)
	res, err = CheckModule(context.Background(), m, st, Options{Detector: DetectorHeaders, Client: c})
	if err != nil || !res.Changed || !res.Invalidated || res.EventSeq != 1 {
		t.Fatalf("expected ETag invalidation seq=1, got (%+v, %v)", res, err)
	}
	stAfter := store.GetState("cor", "doc")
	if !store.Stale(m, stAfter) || !store.IsDue(m, stAfter, time.Now().UTC()) || stAfter.InvalidatedBy != "corridor:headers" {
		t.Fatalf("module not causally due after header invalidation: %+v", stAfter)
	}

	// Reset FreshAsOf via successful fetch, then test Sitemap <lastmod>.
	_, _ = store.PutFilesWithValidators("cor", "doc", []store.File{{Path: store.Path, Content: []byte("v2"), MIMEType: "text/plain"}}, `"v2"`, "")
	st = store.GetState("cor", "doc")
	smLastMod.Store(time.Now().UTC().Add(time.Hour).Format(time.RFC3339))
	res, err = CheckModule(context.Background(), m, st, Options{Detector: DetectorSitemap, Client: c})
	if err != nil || !res.Changed || !res.Invalidated || res.EventSeq != 2 {
		t.Fatalf("expected sitemap invalidation seq=2, got (%+v, %v)", res, err)
	}

	// Test Feed timestamp.
	_, _ = store.PutFilesWithValidators("cor", "doc", []store.File{{Path: store.Path, Content: []byte("v3"), MIMEType: "text/plain"}}, `"v2"`, "")
	st = store.GetState("cor", "doc")
	feedDate.Store(time.Now().UTC().Add(2 * time.Hour).Format(time.RFC1123))
	res, err = CheckModule(context.Background(), m, st, Options{Detector: DetectorFeed, HubURL: srv.URL + "/feed.xml", Client: c})
	if err != nil || !res.Changed || !res.Invalidated || res.EventSeq != 3 {
		t.Fatalf("expected feed invalidation seq=3, got (%+v, %v)", res, err)
	}

	// Test Hub link-set digest diff (baseline -> unchanged -> changed).
	_, _ = store.PutFilesWithValidators("cor", "doc", []store.File{{Path: store.Path, Content: []byte("v4"), MIMEType: "text/plain"}}, `"v2"`, "")
	st = store.GetState("cor", "doc")
	res, err = CheckModule(context.Background(), m, st, Options{Detector: DetectorHub, HubURL: srv.URL + "/hub", Client: c})
	if err != nil || res.Changed {
		t.Fatalf("initial hub baseline should not invalidate: (%+v, %v)", res, err)
	}
	res, err = CheckModule(context.Background(), m, st, Options{Detector: DetectorHub, HubURL: srv.URL + "/hub", Client: c})
	if err != nil || res.Changed {
		t.Fatalf("unchanged hub should not invalidate: (%+v, %v)", res, err)
	}
	hubVer.Store(2)
	res, err = CheckModule(context.Background(), m, st, Options{Detector: DetectorHub, HubURL: srv.URL + "/hub", Client: c})
	if err != nil || !res.Changed || !res.Invalidated || res.EventSeq != 4 {
		t.Fatalf("changed hub should invalidate seq=4: (%+v, %v)", res, err)
	}
}

// A site map or a feed in an older encoding says when a page changed like any other.
func TestCorridorReadsDocumentsThatAreNotUTF8(t *testing.T) {
	if os.Getenv("TIDED_CI_SKIP_LOOPBACK") == "1" {
		t.Skip("requires loopback HTTP")
	}
	t.Setenv("TIDED_HOME", t.TempDir())
	t.Setenv("TIDED_ALLOW_LOOPBACK", "1")
	const fares = "\xf2\xe0\xf0\xe8\xf4\xfb" // "тарифы" in windows-1251
	next := time.Now().UTC().Add(time.Hour)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		const head = `<?xml version="1.0" encoding="windows-1251"?>`
		switch r.URL.Path {
		case "/sitemap.xml":
			_, _ = w.Write([]byte(head + `<urlset><!-- ` + fares + ` --><url><loc>` + srv.URL + `/doc</loc><lastmod>` + next.Format(time.RFC3339) + `</lastmod></url></urlset>`))
		case "/rss.xml":
			_, _ = w.Write([]byte(head + `<rss><channel><item><title>` + fares + `</title><link>` + srv.URL + `/doc</link><pubDate>` + next.Format(time.RFC1123Z) + `</pubDate></item></channel></rss>`))
		case "/atom.xml":
			_, _ = w.Write([]byte(head + `<feed xmlns="http://www.w3.org/2005/Atom"><title>` + fares + `</title><updated>` + next.Format(time.RFC3339) + `</updated></feed>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := fetch.NewClient()
	c.MinInterval = 0
	for i, opts := range []Options{
		{Detector: DetectorSitemap, Client: c},
		{Detector: DetectorFeed, HubURL: srv.URL + "/rss.xml", Client: c},
		{Detector: DetectorFeed, HubURL: srv.URL + "/atom.xml", Client: c},
	} {
		m := store.Module{Project: "cor", Name: "doc" + string(rune('a'+i)), Source: srv.URL + "/doc", Schedule: "24h", Shape: "page"}
		if err := store.Add(m); err != nil {
			t.Fatal(err)
		}
		if _, err := store.PutFilesWithValidators("cor", m.Name, []store.File{{Path: store.Path, Content: []byte("text"), MIMEType: "text/plain"}}, "", ""); err != nil {
			t.Fatal(err)
		}
		res, err := CheckModule(context.Background(), m, store.GetState("cor", m.Name), opts)
		if err != nil || !res.Changed {
			t.Errorf("%s %s: changed %v (%s), error %v", opts.Detector, opts.HubURL, res.Changed, res.Reason, err)
		}
	}
}

// Feeds write the day without a zero in front and name their time zone.
func TestCorridorReadsTheDatesFeedsWrite(t *testing.T) {
	if os.Getenv("TIDED_CI_SKIP_LOOPBACK") == "1" {
		t.Skip("requires loopback HTTP")
	}
	t.Setenv("TIDED_HOME", t.TempDir())
	t.Setenv("TIDED_ALLOW_LOOPBACK", "1")
	east := time.FixedZone("EST", -5*3600)
	dates := map[string]string{
		"/zone.xml": time.Now().Add(time.Hour).In(east).Format(time.RFC1123), // five hours behind when EST is read as UTC
		"/day.xml":  time.Date(time.Now().Year()+1, 3, 1, 10, 0, 0, 0, time.UTC).Format("Mon, 2 Jan 2006 15:04:05") + " GMT",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		date, ok := dates[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(`<rss><channel><item><title>New</title><pubDate>` + date + `</pubDate></item></channel></rss>`))
	}))
	defer srv.Close()
	c := fetch.NewClient()
	c.MinInterval = 0
	for path, date := range dates {
		m := store.Module{Project: "cor", Name: strings.Trim(path, "/.xml"), Source: srv.URL + "/doc", Schedule: "24h", Shape: "page"}
		if err := store.Add(m); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Put("cor", m.Name, []byte("text"), "text/plain"); err != nil {
			t.Fatal(err)
		}
		res, err := CheckModule(context.Background(), m, store.GetState("cor", m.Name), Options{Detector: DetectorFeed, HubURL: srv.URL + path, Client: c})
		if err != nil || !res.Changed {
			t.Errorf("%q: changed %v (%s), error %v", date, res.Changed, res.Reason, err)
		}
	}
}
