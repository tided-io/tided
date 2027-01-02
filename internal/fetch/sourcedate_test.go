package fetch

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// dated answers every address but robots.txt with body, its type and the headers given. The clock of
// the test client stands at 2026-12-01T00:00:00Z.
func dated(contentType, body string, headers ...string) *Client {
	c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/robots.txt" {
			return textResponse(http.StatusNotFound, "text/plain", ""), nil
		}
		if r.URL.Path == "/moved" {
			resp := redirectResponse(http.StatusFound, "/doc")
			resp.Header.Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
			return resp, nil
		}
		resp := textResponse(http.StatusOK, contentType, body)
		for i := 0; i < len(headers); i += 2 {
			resp.Header.Set(headers[i], headers[i+1])
		}
		if (r.Header.Get("If-Modified-Since") != "" && r.Header.Get("If-Modified-Since") == resp.Header.Get("Last-Modified")) || r.Header.Get("If-None-Match") != "" {
			resp.StatusCode = http.StatusNotModified
		}
		return resp, nil
	})
	return c
}

func wantDate(t *testing.T, name string, resp WorkerResponse, asOf, basis string) {
	t.Helper()
	if resp.Error != "" || resp.SourceAsOf != asOf || resp.SourceAsOfBasis != basis {
		t.Errorf("%s: %q by %q, want %q by %q; %s", name, resp.SourceAsOf, resp.SourceAsOfBasis, asOf, basis, resp.Error)
	}
}

const (
	lastWeek     = "Tue, 24 Nov 2026 09:30:00 GMT"
	lastWeekText = "2026-11-24T09:30:00Z"
)

// A document has the date of its Last-Modified header, whatever part of it is asked for.
func TestADocumentIsDatedByItsHeader(t *testing.T) {
	const doc = "<!doctype html><title>Fares</title><p>Adult 200. <a href=/times>Times</a></p>"
	for _, req := range []WorkerRequest{
		{Shape: "page"}, {Shape: "raw"}, {Shape: "json"}, {Shape: "links"}, {Shape: "components"},
		{Shape: "page", Capture: CapturePackage},
		{Shape: "page", Tools: []string{ToolRedirectTrace}},
		{Reader: "csv"},
	} {
		req.Source = "https://example.invalid/doc"
		resp := ExecuteWorkerWithClient(context.Background(), dated("text/html", doc, "Last-Modified", lastWeek), req)
		wantDate(t, req.Shape+req.Capture+req.Reader+strings.Join(req.Tools, ""), resp, lastWeekText, "last-modified")
	}

	// The date is that of the document a redirect led to, and its validators are still not kept.
	resp := ExecuteWorkerWithClient(context.Background(), dated("text/html", doc, "Last-Modified", lastWeek), WorkerRequest{Source: "https://example.invalid/moved", Shape: "page"})
	wantDate(t, "after a redirect", resp, lastWeekText, "last-modified")
	if resp.LastModified != "" {
		t.Errorf("the validator %q of another address was kept", resp.LastModified)
	}
}

// A header that says when the answer was made, or what cannot be, is no date of the document.
func TestAClockIsNoDate(t *testing.T) {
	for name, headers := range map[string][]string{
		"none":                        nil,
		"no date":                     {"Last-Modified", "yesterday"},
		"now":                         {"Last-Modified", "Tue, 01 Dec 2026 00:00:00 GMT"},
		"the moment of the answer":    {"Last-Modified", "Tue, 24 Nov 2026 09:30:00 GMT", "Date", "Tue, 24 Nov 2026 09:30:02 GMT"},
		"ahead":                       {"Last-Modified", "Wed, 02 Dec 2026 00:00:00 GMT"},
		"a clock that was never set":  {"Last-Modified", "Thu, 01 Jan 1970 00:00:00 GMT"},
		"ahead of a server too early": {"Last-Modified", "Tue, 24 Nov 2026 09:30:00 GMT", "Date", "Mon, 23 Nov 2026 09:30:00 GMT"},
	} {
		resp := ExecuteWorkerWithClient(context.Background(), dated("text/html", "<p>text</p>", headers...), WorkerRequest{Source: "https://example.invalid/doc", Shape: "page"})
		wantDate(t, name, resp, "", "")
	}
}

// A 304 says the document still has the date it was asked about.
func TestAnUnchangedDocumentKeepsItsDate(t *testing.T) {
	c := dated("text/html", "<p>text</p>", "Last-Modified", lastWeek)
	resp := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.invalid/doc", Shape: "page", LastModified: lastWeek})
	if !resp.NotModified {
		t.Fatalf("outcome %s, want a 304", resp.Outcome)
	}
	wantDate(t, "named by the answer", resp, lastWeekText, "last-modified")

	c = dated("text/html", "<p>text</p>")
	resp = ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.invalid/doc", Shape: "page", ETag: `"v1"`, LastModified: lastWeek})
	wantDate(t, "named by the request", resp, lastWeekText, "last-modified")
	resp = ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.invalid/feed", Shape: "feed", ETag: `"v1"`, LastModified: lastWeek})
	wantDate(t, "a feed", resp, "", "")
}

// A feed has the date of its newest entry, and its own only when no entry has one.
func TestAFeedIsDatedByItsNewestEntry(t *testing.T) {
	rss := func(channel, items string) string {
		return `<rss version="2.0" xmlns:dc="http://purl.org/dc/elements/1.1/"><channel><title>News</title>` + channel + items + `</channel></rss>`
	}
	for _, tc := range []struct{ name, body, asOf, basis string }{
		{"rss", rss("<lastBuildDate>Mon, 30 Nov 2026 23:00:00 GMT</lastBuildDate>",
			"<item><pubDate>Sun, 1 Nov 2026 08:00:00 EST</pubDate></item><item><pubDate>Tue, 24 Nov 2026 10:30:00 +0100</pubDate></item><item><title>undated</title></item>"),
			lastWeekText, "item-max"},
		{"rss with dublin core dates", rss("", "<item><dc:date>2026-11-24T09:30:00Z</dc:date></item>"), lastWeekText, "item-max"},
		{"rss 1.0", `<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns="http://purl.org/rss/1.0/"><channel><title>News</title></channel><item><dc:date>2026-11-24T10:30+01:00</dc:date></item><item><dc:date>2026-11-02</dc:date></item></rdf:RDF>`,
			lastWeekText, "item-max"},
		{"atom", `<feed xmlns="http://www.w3.org/2005/Atom"><updated>2026-11-30T23:00:00Z</updated><entry><updated>2026-11-24T09:30:00Z</updated></entry><entry><updated>2025-01-01T00:00:00Z</updated></entry></feed>`,
			lastWeekText, "item-max"},
		{"an entry of next week", rss("", "<item><pubDate>Tue, 08 Dec 2026 09:30:00 GMT</pubDate></item><item><pubDate>"+lastWeek+"</pubDate></item>"), lastWeekText, "item-max"},
		{"entries without a date", rss("<lastBuildDate>"+lastWeek+"</lastBuildDate>", "<item><title>One</title></item>"), lastWeekText, "feed-updated"},
		{"atom without entries", `<feed xmlns="http://www.w3.org/2005/Atom"><updated>2026-11-24T09:30:00Z</updated></feed>`, lastWeekText, "feed-updated"},
		{"written for the answer", rss("<lastBuildDate>Tue, 01 Dec 2026 00:00:00 GMT</lastBuildDate>", "<item><title>One</title></item>"), "", ""},
		{"no feed", "<p>Closed</p>", "", ""},
	} {
		c := dated("application/rss+xml", tc.body, "Last-Modified", "Mon, 30 Nov 2026 22:00:00 GMT")
		resp := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.invalid/feed", Shape: "feed"})
		wantDate(t, tc.name, resp, tc.asOf, tc.basis)
	}
}

// What a worker, a driver or a reader gives as a date is kept with its basis, when it can be true.
func TestTheKeeperChecksADateItIsGiven(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	text := func(t time.Time) string { return t.Format(time.RFC3339) }
	yesterday := now.AddDate(0, 0, -1)
	for _, tc := range []struct {
		name, asOf, basis string
		kept              bool
	}{
		{"with its basis", text(yesterday), "reader-meta", true},
		{"without one", text(yesterday), "", false},
		{"with one that says none", text(yesterday), "none", false},
		{"with one nobody knows", text(yesterday), "rumour", false},
		{"ahead", text(now.Add(time.Hour)), "reader-meta", false},
		{"no date", "last week", "reader-meta", false},
		{"a basis alone", "", "reader-meta", false},
	} {
		resp := normalizeResponse(WorkerResponse{Outcome: OutcomeFetched, SourceAsOf: tc.asOf, SourceAsOfBasis: tc.basis})
		meta := resp.StoreMeta()
		if kept := resp.SourceAsOf == tc.asOf && resp.SourceAsOfBasis == tc.basis && meta.SourceAsOf.Equal(yesterday) && meta.SourceAsOfBasis == tc.basis; kept != tc.kept {
			t.Errorf("%s: kept %v, want %v: %q by %q, stored %v", tc.name, kept, tc.kept, resp.SourceAsOf, resp.SourceAsOfBasis, meta.SourceAsOf)
		}
		if !tc.kept && (resp.SourceAsOf != "" || resp.SourceAsOfBasis != "" || !meta.SourceAsOf.IsZero()) {
			t.Errorf("%s: a part of it was kept: %q by %q", tc.name, resp.SourceAsOf, resp.SourceAsOfBasis)
		}
	}
}

// The date a file holds comes before that of the header it was sent with.
func TestAReadersDateComesFirst(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the reader is a shell script")
	}
	for _, tc := range []struct{ name, answer, asOf, basis string }{
		{"a date", `,"source_as_of":"2026-11-02T08:00:00Z","source_as_of_basis":"reader-meta"`, "2026-11-02T08:00:00Z", "reader-meta"},
		{"a date with words of its own for the basis", `,"source_as_of":"2026-11-02T08:00:00Z","source_as_of_basis":"core_properties"`, "2026-11-02T08:00:00Z", "reader-meta"},
		{"none", `,"source_as_of_basis":"none"`, lastWeekText, "last-modified"},
		{"one that lies ahead", `,"source_as_of":"2030-01-01T00:00:00Z","source_as_of_basis":"reader-meta"`, lastWeekText, "last-modified"},
	} {
		bin := filepath.Join(t.TempDir(), "tided-reader-minutes")
		script := "#!/bin/sh\ncat >/dev/null\nprintf '%s' '" + `{"schema":"tided.reader/v1","text":"Minutes","mime_type":"text/plain"` + tc.answer + "}'\n"
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		c := dated("application/msword", "\xd0\xcf\x11\xe0", "Last-Modified", lastWeek)
		resp := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.invalid/minutes.doc", Reader: "minutes", ReaderBin: bin})
		wantDate(t, tc.name, resp, tc.asOf, tc.basis)
	}
}
