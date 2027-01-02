package fetch

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/tided-io/tided/internal/netguard"
)

func TestRefreshDirectiveReadsContentLikeABrowser(t *testing.T) {
	for _, tc := range []struct {
		content string
		delay   int
		target  string
		ok      bool
	}{
		{"0; url=/a", 0, "/a", true},
		{"0;URL=/a", 0, "/a", true},
		{" 5 ; url = \"/a b\" trailing", 5, "/a b", true},
		{"0; url='/a'", 0, "/a", true},
		{"0, /a", 0, "/a", true},
		{"0 /a", 0, "/a", true},
		{"0;'/quoted'rest", 0, "/quoted", true},
		{"0", 0, "", true},
		{"0;", 0, "", true},
		{"0; url=", 0, "", true},
		{"1.9; url=x", 1, "x", true},
		{".5; url=x", 0, "x", true},
		{"0; u=x", 0, "u=x", true},
		{"0; urlx", 0, "urlx", true},
		{"0; url", 0, "url", true},
		{"0; ur", 0, "ur", true},
		{"0; https://example.org/next", 0, "https://example.org/next", true},
		{"", 0, "", false},
		{"soon", 0, "", false},
		{"; url=/a", 0, "", false},
		{"url=/a", 0, "", false},
		{"0x; url=/a", 0, "", false},
		{"-1; url=/a", 0, "", false},
	} {
		delay, target, ok := refreshDirective(tc.content)
		if delay != tc.delay || target != tc.target || ok != tc.ok {
			t.Errorf("refreshDirective(%q) = %d %q %v, want %d %q %v", tc.content, delay, target, ok, tc.delay, tc.target, tc.ok)
		}
	}
	if delay, _, ok := refreshDirective("99999999999999999999999; url=/a"); !ok || delay <= 0 {
		t.Errorf("a delay too long to count: delay=%d ok=%v, want a long valid delay", delay, ok)
	}
}

func TestInstantRefreshTarget(t *testing.T) {
	doc, _ := url.Parse("https://docs.example/old/page?x=1")
	meta := func(content string) string {
		return `<html><head><meta http-equiv="refresh" content="` + content + `"></head><body>Moved.</body></html>`
	}
	for _, tc := range []struct {
		name, body, want string
	}{
		{"instant, relative", meta("0; url=new"), "https://docs.example/old/new"},
		{"less than a second", meta("0.9; url=/new"), "https://docs.example/new"},
		{"another host", meta("0; url=https://other.example/"), "https://other.example/"},
		{"attribute name in capitals", `<META HTTP-EQUIV="Refresh" CONTENT="0; URL=/new">`, "https://docs.example/new"},
		{"declared in the body", `<body><p>Moved.</p><meta http-equiv="refresh" content="0; url=/new"></body>`, "https://docs.example/new"},
		{"base href", `<head><base href="/base/"><meta http-equiv="refresh" content="0; url=new"></head>`, "https://docs.example/base/new"},
		{"the first base counts", `<head><base href="/base/"><base href="/later/"><meta http-equiv="refresh" content="0; url=new"></head>`, "https://docs.example/base/new"},
		{"a base without an address is none", `<head><base target="_blank"><base href="/base/"><meta http-equiv="refresh" content="0; url=new"></head>`, "https://docs.example/base/new"},
		{"a base that is a script is none", `<head><base href="javascript:void(0)"><meta http-equiv="refresh" content="0; url=new"></head>`, "https://docs.example/old/new"},
		{"a base that is data is none", `<head><base href="data:text/html,x"><meta http-equiv="refresh" content="0; url=new"></head>`, "https://docs.example/old/new"},
		{"a base that does not parse is none", `<head><base href="http://[::bad/"><meta http-equiv="refresh" content="0; url=new"></head>`, "https://docs.example/old/new"},
		{"a base after the declaration", `<head><meta http-equiv="refresh" content="0; url=new"><base href="/base/"></head>`, "https://docs.example/old/new"},
		{"a base inside a template", `<head><template><base href="/base/"></template><meta http-equiv="refresh" content="0; url=new"></head>`, "https://docs.example/old/new"},
		{"a base in a drawing is another element", `<svg><base href="/base/"></svg><meta http-equiv="refresh" content="0; url=new">`, "https://docs.example/old/new"},
		{"white space around the address", meta("0; url=' /new '"), "https://docs.example/new"},
		{"backslashes in the path", meta(`0; url=\guide\new?q=a\b#c\d`), `https://docs.example/guide/new?q=a\b#c%5Cd`},
		{"backslashes in front of a host", meta(`0; url=https:\\other.example\new`), "https://other.example/new"},
		{"backslashes in a base", `<head><base href="\base\"><meta http-equiv="refresh" content="0; url=new"></head>`, "https://docs.example/base/new"},
		{"an unreadable declaration is skipped", `<meta http-equiv="refresh" content="soon"><meta http-equiv="refresh" content="0; url=/new">`, "https://docs.example/new"},
		{"one whose address does not parse is skipped", `<meta http-equiv="refresh" content="0; url=http://[::bad/"><meta http-equiv="refresh" content="0; url=/new">`, "https://docs.example/new"},
		{"one that names a script is skipped", `<meta http-equiv="refresh" content="0; url=javascript:void(0)"><meta http-equiv="refresh" content="0; url=/new">`, "https://docs.example/new"},
		{"one second is a page with a timer", meta("1; url=/new"), ""},
		{"ten seconds", meta("10; url=/promo"), ""},
		{"the first readable declaration decides", `<meta http-equiv="refresh" content="30; url=/later"><meta http-equiv="refresh" content="0; url=/new">`, ""},
		{"a reload", meta("0"), ""},
		{"a reload is a declaration that decides", `<meta http-equiv="refresh" content="0"><meta http-equiv="refresh" content="0; url=/new">`, ""},
		{"a reload by address", meta("0; url=/old/page?x=1"), ""},
		{"a reload with a fragment", meta("0; url=/old/page?x=1#top"), ""},
		{"a reload by the whole address, spelled another way", meta("0; url=HTTPS://Docs.Example:443/old/./p%61ge?x=1"), ""},
		{"the same path with another query", meta("0; url=/old/page?x=2"), "https://docs.example/old/page?x=2"},
		{"inside a template", `<body><template><meta http-equiv="refresh" content="0; url=/new"></template><p>Page</p></body>`, ""},
		{"inside noscript", `<head><noscript><meta http-equiv="refresh" content="0; url=/nojs"></noscript></head><body>App</body>`, ""},
		{"a script", meta("0; url=javascript:void(0)"), ""},
		{"an address without a host", meta("0; url=https:///new"), ""},
		{"an address with a stray percent sign", meta("0; url=/100%"), ""},
		{"not a web address", meta("0; url=ftp://docs.example/new"), ""},
		{"another http-equiv", `<meta http-equiv="content-type" content="text/html; charset=utf-8">`, ""},
		{"no declaration", `<html><body><p>A page about http and equivalence.</p></body></html>`, ""},
		{"in a comment", `<!-- <meta http-equiv="refresh" content="0; url=/new"> --><p>Page</p>`, ""},
		{"in script text", `<script>var s = '<meta http-equiv="refresh" content="0; url=/new">';</script><p>Page</p>`, ""},
	} {
		got, ok := instantRefreshTarget([]byte(tc.body), "", doc)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("%s: target = %q %v, want %q", tc.name, got, ok, tc.want)
		}
	}
	if got, _ := instantRefreshTarget([]byte(meta("0; url=/new?city=東京")), "shift_jis", doc); got != "https://docs.example/new?city=%93%8C%8B%9E" {
		t.Errorf("a page in Shift_JIS sends its reader to %q", got)
	}
	for _, body := range []string{"", "-", "http-equi", "p-equiv", strings.Repeat("-", 64), "x http-EQUIV y"} {
		want := strings.Contains(strings.ToLower(body), "http-equiv")
		if got := mayDeclareRefresh([]byte(body)); got != want {
			t.Errorf("mayDeclareRefresh(%q) = %v, want %v", body, got, want)
		}
	}
}

// refreshSite serves /old -> 302 -> /stub -> instant refresh -> /guide, plus the pages the
// cases below name. hits counts every request by path.
func refreshSite(hits map[string]int, robots string, extra map[string]*http.Response) roundTripFunc {
	return func(r *http.Request) (*http.Response, error) {
		hits[r.URL.Host+r.URL.Path]++
		if resp, ok := extra[r.URL.Host+r.URL.Path]; ok {
			return resp, nil
		}
		switch r.URL.Path {
		case "/robots.txt":
			if robots == "" {
				return textResponse(404, "text/plain", ""), nil
			}
			return textResponse(200, "text/plain", robots), nil
		case "/old":
			return redirectResponse(302, "/stub"), nil
		case "/stub":
			resp := textResponse(200, "text/html; charset=utf-8", `<html><head><meta http-equiv="refresh" content="0; url=guide"></head><body><p>This page has a new address.</p></body></html>`)
			resp.Header.Set("ETag", `"stub-1"`)
			return resp, nil
		case "/guide":
			resp := textResponse(200, "text/html", `<html><body><h1>Field guide</h1><p>Forty species.</p></body></html>`)
			resp.Header.Set("ETag", `"guide-1"`)
			return resp, nil
		}
		return textResponse(404, "text/plain", ""), nil
	}
}

func TestFetchFollowsAnInstantRefreshAsARedirectHop(t *testing.T) {
	hits := map[string]int{}
	c, _, _ := newTestClient(refreshSite(hits, "", nil))
	ctx := withInstantRefresh(context.Background())

	res, err := c.FetchConditional(ctx, "https://docs.example/old", 0, "", "")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if res.FinalURL != "https://docs.example/guide" || !strings.Contains(string(res.Body), "Field guide") || res.StatusCode != 200 {
		t.Fatalf("final=%q status=%d body=%q, want the guide page", res.FinalURL, res.StatusCode, res.Body)
	}
	if res.ETag != "" || res.LastModified != "" {
		t.Fatalf("validators of a later hop were kept: etag=%q last-modified=%q", res.ETag, res.LastModified)
	}
	if hits["docs.example/old"] != 1 || hits["docs.example/stub"] != 1 || hits["docs.example/guide"] != 1 {
		t.Fatalf("requests: %v, want one each for old, stub and guide", hits)
	}

	// Without the option the document the address returned is kept, validators and all.
	plain, err := c.FetchConditional(context.Background(), "https://docs.example/stub", 0, "", "")
	if err != nil {
		t.Fatalf("plain fetch: %v", err)
	}
	if plain.FinalURL != "https://docs.example/stub" || !strings.Contains(string(plain.Body), "This page has a new address.") || plain.ETag != `"stub-1"` {
		t.Fatalf("plain fetch: final=%q etag=%q body=%q, want the stub page", plain.FinalURL, plain.ETag, plain.Body)
	}

	// A traced fetch records the declaration and stays on the page.
	traced, err := c.FetchConditionalWithOptions(ctx, "https://docs.example/stub", 0, "", "", true)
	if err != nil {
		t.Fatalf("traced fetch: %v", err)
	}
	if traced.FinalURL != "https://docs.example/stub" || traced.RedirectTrace == nil || len(traced.RedirectTrace.MetaRefreshTargets) != 1 ||
		traced.RedirectTrace.MetaRefreshTargets[0].ResolvedTarget != "https://docs.example/guide" {
		t.Fatalf("traced fetch: final=%q trace=%+v, want the stub page with its declaration recorded", traced.FinalURL, traced.RedirectTrace)
	}
}

func TestInstantRefreshTargetObeysTheRedirectRules(t *testing.T) {
	refreshTo := func(target string) *http.Response {
		return textResponse(200, "text/html", `<meta http-equiv="refresh" content="0; url=`+target+`"><p>Moved.</p>`)
	}
	ctx := withInstantRefresh(context.Background())

	t.Run("robots.txt", func(t *testing.T) {
		hits := map[string]int{}
		c, _, _ := newTestClient(refreshSite(hits, "User-agent: *\nDisallow: /guide\n", nil))
		_, err := c.FetchConditional(ctx, "https://docs.example/old", 0, "", "")
		if class, reason, _, _ := ClassifyError(err); err == nil || class != OutcomeFailedPermanent || reason != ReasonRobotsDisallow {
			t.Fatalf("err=%v class=%q reason=%q, want a robots refusal", err, class, reason)
		}
		if hits["docs.example/guide"] != 0 {
			t.Fatalf("a disallowed refresh target was requested: %v", hits)
		}
	})

	t.Run("loop", func(t *testing.T) {
		hits := map[string]int{}
		c, _, _ := newTestClient(refreshSite(hits, "", map[string]*http.Response{
			"docs.example/a": refreshTo("/b"), "docs.example/b": refreshTo("/a"),
		}))
		_, err := c.FetchConditional(ctx, "https://docs.example/a", 0, "", "")
		if class, reason, _, _ := ClassifyError(err); err == nil || class != OutcomeFailedPermanent || reason != ReasonRedirectRefused {
			t.Fatalf("err=%v class=%q reason=%q, want redirect_refused", err, class, reason)
		}
	})

	t.Run("https to http", func(t *testing.T) {
		hits := map[string]int{}
		c, _, _ := newTestClient(refreshSite(hits, "", map[string]*http.Response{
			"docs.example/down": refreshTo("http://docs.example/guide"),
		}))
		_, err := c.FetchConditional(ctx, "https://docs.example/down", 0, "", "")
		if _, reason, _, _ := ClassifyError(err); err == nil || reason != ReasonRedirectRefused || hits["docs.example/guide"] != 0 {
			t.Fatalf("err=%v reason=%q hits=%v, want the step down refused before any request", err, reason, hits)
		}
	})

	t.Run("blocked host", func(t *testing.T) {
		hits := map[string]int{}
		c, _, _ := newTestClient(refreshSite(hits, "", map[string]*http.Response{
			"docs.example/in": refreshTo("https://127.0.0.1/admin"),
		}))
		c.NetPolicy = &netguard.Policy{}
		_, err := c.FetchConditional(ctx, "https://docs.example/in", 0, "", "")
		if _, reason, _, _ := ClassifyError(err); err == nil || reason != ReasonRedirectRefused || hits["127.0.0.1/admin"] != 0 {
			t.Fatalf("err=%v reason=%q hits=%v, want the loopback target refused before any request", err, reason, hits)
		}
	})

	t.Run("redirect hosts", func(t *testing.T) {
		hits := map[string]int{}
		c, _, _ := newTestClient(refreshSite(hits, "", map[string]*http.Response{
			"docs.example/out": refreshTo("https://elsewhere.example/guide"),
		}))
		list, err := ParseHostList("docs.example")
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.FetchConditional(withRedirectHosts(ctx, list), "https://docs.example/out", 0, "", "")
		if _, reason, _, _ := ClassifyError(err); err == nil || reason != ReasonRedirectRefused || hits["elsewhere.example/guide"] != 0 {
			t.Fatalf("err=%v reason=%q hits=%v, want a host outside the list refused before any request", err, reason, hits)
		}
	})
}

func TestWorkerFollowsAnInstantRefreshOnlyForPagesItReads(t *testing.T) {
	for _, tc := range []struct {
		name      string
		req       WorkerRequest
		wantFinal string
	}{
		{"page", WorkerRequest{Shape: "page"}, "https://docs.example/guide"},
		{"components", WorkerRequest{Shape: "components"}, "https://docs.example/guide"},
		{"links", WorkerRequest{Shape: "links"}, "https://docs.example/guide"},
		{"raw keeps the response", WorkerRequest{Shape: "raw"}, "https://docs.example/stub"},
		{"json keeps the response", WorkerRequest{Shape: "json"}, "https://docs.example/stub"},
		{"feed keeps the response", WorkerRequest{Shape: "feed"}, "https://docs.example/stub"},
		{"a package keeps the response", WorkerRequest{Shape: "page", Capture: CapturePackage}, "https://docs.example/stub"},
		{"a traced fetch keeps the response", WorkerRequest{Shape: "page", Tools: []string{ToolRedirectTrace}}, "https://docs.example/stub"},
	} {
		hits := map[string]int{}
		c, _, _ := newTestClient(refreshSite(hits, "", nil))
		req := tc.req
		req.Source = "https://docs.example/old"
		resp := ExecuteWorkerWithClient(context.Background(), c, req)
		if resp.Error != "" || resp.FinalURL != tc.wantFinal {
			t.Errorf("%s: final=%q error=%q, want %q", tc.name, resp.FinalURL, resp.Error, tc.wantFinal)
		}
		if followed := hits["docs.example/guide"] == 1; followed != (tc.wantFinal == "https://docs.example/guide") {
			t.Errorf("%s: requests %v do not match the final address %q", tc.name, hits, tc.wantFinal)
		}
	}
}

// Only an HTML document declares a refresh. A body the source sent no type for is one when it
// starts like HTML, as the rest of the worker reads it: prose that shows a declaration makes none.
func TestARefreshIsFollowedOnlyInAnHTMLDocument(t *testing.T) {
	const declaration = `<meta http-equiv="refresh" content="0; url=/guide">`
	const moved = "<!doctype html><title>Moved</title>" + declaration + "<p>Moved.</p>"
	for _, tc := range []struct{ contentType, body, want string }{
		{"application/xhtml+xml", moved, "https://docs.example/guide"},
		{"", moved, "https://docs.example/guide"},
		{"", "# Redirects\n\nWrite `" + declaration + "` in the head of a page.\n", "https://docs.example/moved"},
		{"text/plain", moved, "https://docs.example/moved"},
	} {
		hits := map[string]int{}
		c, _, _ := newTestClient(refreshSite(hits, "", map[string]*http.Response{
			"docs.example/moved": textResponse(200, tc.contentType, tc.body),
		}))
		resp := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://docs.example/moved", Shape: "page"})
		if resp.Error != "" || resp.FinalURL != tc.want {
			t.Errorf("%q %.40q: final=%q error=%q, want %q", tc.contentType, tc.body, resp.FinalURL, resp.Error, tc.want)
		}
	}
}

func TestPagesWalkFollowsAnInstantRefresh(t *testing.T) {
	hits := map[string]int{}
	c, _, _ := newTestClient(refreshSite(hits, "", map[string]*http.Response{
		"docs.example/docs/": textResponse(200, "text/html", `<a href="old.html">Old</a>`),
		"docs.example/docs/old.html": textResponse(200, "text/html",
			`<meta http-equiv="refresh" content="0; url=new.html"><p>Moved.</p>`),
		"docs.example/docs/new.html": textResponse(200, "text/html", `<h1>New page</h1>`),
	}))
	resp := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://docs.example/docs/", Shape: "pages", MaxPages: 10})
	if resp.Error != "" {
		t.Fatalf("pages walk: %s", resp.Error)
	}
	var paths []string
	var text string
	for _, f := range resp.Files {
		paths = append(paths, f.Path)
		text += string(f.Content)
	}
	if !strings.Contains(text, "New page") || strings.Contains(text, "Moved.") {
		t.Fatalf("files %v hold %q, want the page the refresh leads to and not the stub", paths, text)
	}
}
