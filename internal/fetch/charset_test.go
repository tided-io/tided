package fetch

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tided-io/tided/internal/pagecomp"
)

// A page in Shift_JIS, one of the encodings older sites still write: "fares" and "timetable".
const (
	sjisFares = "\x89^\x92\xc0"
	sjisTimes = "\x8e\x9e\x8d\x8f\x95\\"
	textFares = "運賃"
	textTimes = "時刻表"
	sjisPage  = "<!doctype html><html><head><title>" + sjisFares + "</title></head><body><h1>" + sjisFares + `</h1><p><a href="/times">` + sjisTimes + "</a></p></body></html>"
	sjisFeed  = `<?xml version="1.0" encoding="Shift_JIS"?><rss version="2.0"><channel><title>` + sjisFares + "</title><item><title>" + sjisTimes + "</title><link>https://example.invalid/times</link></item></channel></rss>"
	sjisCSV   = "name,price\n" + sjisFares + ",200\n"
	sjisJSON  = `{"name":"` + sjisFares + `"}`
)

func oneDocument(t *testing.T, contentType, body string) *Client {
	t.Helper()
	c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/robots.txt" {
			return textResponse(http.StatusNotFound, "text/plain", ""), nil
		}
		return textResponse(http.StatusOK, contentType, body), nil
	})
	return c
}

func fileNamed(t *testing.T, resp WorkerResponse, path string) string {
	t.Helper()
	for _, f := range resp.Files {
		if f.Path == path {
			return string(f.Content)
		}
	}
	t.Fatalf("no %q among %d files; %s", path, len(resp.Files), resp.Error)
	return ""
}

// Whatever part of a document is asked for is read in the encoding of the document.
func TestEveryShapeReadsTheEncodingOfThePage(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, body string
		req                     WorkerRequest
		want                    []string
	}{
		{"page", "text/html; charset=Shift_JIS", sjisPage, WorkerRequest{Shape: "page"}, []string{textFares, textTimes}},
		{"links", "text/html; charset=Shift_JIS", sjisPage, WorkerRequest{Shape: "links"}, []string{textTimes, "https://example.invalid/times"}},
		{"components", "text/html; charset=Shift_JIS", sjisPage, WorkerRequest{Shape: "components"}, []string{textFares, `"charset": "shift_jis"`}},
		{"feed", "application/rss+xml", sjisFeed, WorkerRequest{Shape: "feed"}, []string{"feed: " + textFares, "1. " + textTimes}},
		{"json", "application/json; charset=Shift_JIS", sjisJSON, WorkerRequest{Shape: "json"}, []string{textFares}},
		{"csv reader", "text/csv; charset=Shift_JIS", sjisCSV, WorkerRequest{Reader: "csv"}, []string{textFares}},
		{"json reader", "application/json; charset=Shift_JIS", sjisJSON, WorkerRequest{Reader: "json-select", ReaderOptions: map[string]any{"select": "name"}}, []string{textFares}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.Source, tc.req.MaxBytes = "https://example.invalid/fares", 64<<10
			resp := ExecuteWorkerWithClient(context.Background(), oneDocument(t, tc.contentType, tc.body), tc.req)
			got := fileNamed(t, resp, "index")
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("%q is not in %q", want, got)
				}
			}
			if strings.Contains(tc.contentType, "html") && resp.Title != textFares {
				t.Errorf("title %q, want %q", resp.Title, textFares)
			}
			if resp.RawBytes != len(tc.body) {
				t.Errorf("raw bytes %d, want the %d of the response", resp.RawBytes, len(tc.body))
			}
		})
	}
}

// What is asked for as it came is stored as it came.
func TestTheBytesAskedForStayTheBytesSent(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, body, path string
		req                           WorkerRequest
	}{
		{"raw", "text/html; charset=Shift_JIS", sjisPage, "index", WorkerRequest{Shape: "raw"}},
		{"kept beside a reader's text", "text/csv; charset=Shift_JIS", sjisCSV, "raw", WorkerRequest{Reader: "csv", KeepRaw: true}},
		{"of a captured package", "text/html; charset=Shift_JIS", sjisPage, "raw.html", WorkerRequest{Shape: "page", Capture: CapturePackage}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.Source, tc.req.MaxBytes = "https://example.invalid/fares", 64<<10
			resp := ExecuteWorkerWithClient(context.Background(), oneDocument(t, tc.contentType, tc.body), tc.req)
			if got := fileNamed(t, resp, tc.path); got != tc.body {
				t.Errorf("%s holds %q, want the response %q", tc.path, got, tc.body)
			}
		})
	}
}

// The parts of a captured page say which bytes they were read from.
func TestThePartsOfAPackageNameTheEncoding(t *testing.T) {
	resp := ExecuteWorkerWithClient(context.Background(), oneDocument(t, "text/html; charset=Shift_JIS", sjisPage),
		WorkerRequest{Source: "https://example.invalid/fares", Shape: "page", Capture: CapturePackage, MaxBytes: 64 << 10})
	if links := fileNamed(t, resp, "links.txt"); !strings.Contains(links, textTimes) {
		t.Errorf("links.txt holds %q", links)
	}
	var doc pagecomp.Document
	if err := json.Unmarshal([]byte(fileNamed(t, resp, "components.json")), &doc); err != nil {
		t.Fatal(err)
	}
	text := strings.NewReplacer(sjisFares, textFares, sjisTimes, textTimes).Replace(sjisPage)
	if doc.Input.Charset != "shift_jis" {
		t.Errorf("charset %q, want shift_jis", doc.Input.Charset)
	}
	if err := pagecomp.Validate(doc, []byte(text)); err != nil {
		t.Errorf("the spans are not those of the page in UTF-8: %v", err)
	}
}

// A crawl reads every page in its own encoding, and a page that sends its reader on at once does
// so whatever it is written in.
func TestACrawlAndARedirectInHTMLReadTheEncoding(t *testing.T) {
	wide := func(s string) string {
		var b strings.Builder
		for _, r := range s {
			b.WriteByte(byte(r))
			b.WriteByte(byte(r >> 8))
		}
		return b.String()
	}
	c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/robots.txt":
			return textResponse(http.StatusNotFound, "text/plain", ""), nil
		case "/fares":
			return textResponse(http.StatusOK, "text/html; charset=Shift_JIS", sjisPage), nil
		case "/times":
			return textResponse(http.StatusOK, "text/html; charset=EUC-JP", "<p>\xb1\xbf\xc4\xc2</p>"), nil
		default:
			return textResponse(http.StatusOK, "text/html", "\xff\xfe"+wide(`<!doctype html><meta http-equiv="refresh" content="0; url=/fares">`)), nil
		}
	})
	files, err := c.CrawlPages(context.Background(), "https://example.invalid/fares", PagesOptions{MaxPages: 5, MaxBytes: 64 << 10})
	if err != nil || len(files) != 2 {
		t.Fatalf("%d pages, error %v", len(files), err)
	}
	for _, f := range files {
		if !strings.Contains(string(f.Content), textFares) {
			t.Errorf("%s holds %q, want %q in it", f.Path, f.Content, textFares)
		}
	}
	resp := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.invalid/old", Shape: "page", MaxBytes: 64 << 10})
	if resp.FinalURL != "https://example.invalid/fares" {
		t.Errorf("the redirect led to %q, %s", resp.FinalURL, resp.Error)
	}
}

// A reader that is a program of its own reads the file itself, and its text is what is stored.
func TestAnExternalReaderGetsTheFileAsItCame(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the reader is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "tided-reader-table")
	script := "#!/bin/sh\ncat >'" + dir + "/asked'\nprintf '%s' '" + `{"schema":"tided.reader/v1","text":"` + textFares + `","mime_type":"text/plain"}` + "'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := oneDocument(t, "text/csv; charset=Shift_JIS", sjisCSV)
	resp := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.invalid/fares", Reader: "table", ReaderBin: bin, KeepRaw: true, MaxBytes: 64 << 10})
	if got := fileNamed(t, resp, "index"); got != textFares {
		t.Errorf("the text is %q, want %q", got, textFares)
	}
	if got := fileNamed(t, resp, "raw"); got != sjisCSV {
		t.Errorf("the raw file is %q, want %q", got, sjisCSV)
	}
	var asked struct {
		Content []byte `json:"content_base64"`
	}
	if sent, err := os.ReadFile(filepath.Join(dir, "asked")); err != nil || json.Unmarshal(sent, &asked) != nil || string(asked.Content) != sjisCSV {
		t.Errorf("the reader was given %q, error %v, want %q", asked.Content, err, sjisCSV)
	}
}

// A server of such a page reads the query of its links in the encoding of the page, and no other.
func TestALinkIsAskedForInTheEncodingOfThePage(t *testing.T) {
	const body = `<!doctype html><a href="/fares/to?city=` + sjisFares + `">` + sjisTimes + `</a>`
	const want = "city=%89%5E%92%C0"
	asked := ""
	c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/robots.txt":
			return textResponse(http.StatusNotFound, "text/plain", ""), nil
		case "/fares/to":
			asked = r.URL.RawQuery
		}
		return textResponse(http.StatusOK, "text/html; charset=Shift_JIS", body), nil
	})
	if _, err := c.CrawlPages(context.Background(), "https://example.invalid/fares/", PagesOptions{MaxPages: 2, MaxBytes: 64 << 10}); err != nil {
		t.Fatal(err)
	}
	if asked != want {
		t.Errorf("the crawl asked for %q, want %q", asked, want)
	}
	for _, shape := range []string{"links", "components"} {
		resp := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://example.invalid/fares/", Shape: shape, MaxBytes: 64 << 10})
		if got := fileNamed(t, resp, "index"); !strings.Contains(got, want) {
			t.Errorf("shape %s holds %q, want %q in it", shape, got, want)
		}
	}
}
