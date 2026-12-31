package fetch

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestPageTitle(t *testing.T) {
	for _, tc := range []struct{ name, contentType, body, want string }{
		{"the title", "text/html", "<!doctype html><title>Harbour notes</title><h1>Notes</h1>", "Harbour notes"},
		{"entities and lines", "text/html; charset=utf-8", "<head><title>\n  Boats &amp;\n\tferries \n</title></head>", "Boats & ferries"},
		{"markup is text in it", "text/html", "<title>The <b> element</title>", "The <b> element"},
		{"the first one", "text/html", "<title>One</title><title>Two</title>", "One"},
		{"an empty one is passed over", "text/html", "<title> </title><title></title><title>Two</title>", "Two"},
		{"a drawing names itself", "text/html", "<body><svg><title>Menu</title></svg><title>Page</title>", "Page"},
		{"only a drawing", "text/html", "<body><svg><title>Menu</title></svg><p>text</p>", ""},
		{"a template is no part of the page", "text/html", "<template><title>Later</title></template><p>text</p>", ""},
		{"codes a terminal obeys", "text/html", "<title>a\x1b[31mb\u0085c</title>", "a [31mb c"},
		{"none", "text/html", "<h1>Notes</h1>", ""},
		{"no HTML", "text/plain", "<title>Harbour notes</title>", ""},
		{"no type", "", "<!doctype html><title>Harbour notes</title>", "Harbour notes"},
		{"a long one", "text/html", "<title>" + strings.Repeat("ü", maxTitle+1) + "</title>", strings.Repeat("ü", maxTitle) + "…"},
	} {
		if got := pageTitle(tc.contentType, []byte(tc.body)); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The title comes with the page, whatever part of the page is asked for, and is not in its text.
func TestTheTitleComesWithThePage(t *testing.T) {
	const page = "<!doctype html><title>Harbour notes</title><h1>Ferries</h1><p>" + "The ferry leaves the north pier at nine. <a href=/times>Times</a>"
	for _, req := range []WorkerRequest{
		{Shape: "page"},
		{Shape: "raw"},
		{Shape: "links"},
		{Shape: "components"},
		{Shape: "page", Capture: CapturePackage},
	} {
		c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/robots.txt" {
				return textResponse(http.StatusNotFound, "text/plain", ""), nil
			}
			return textResponse(http.StatusOK, "text/html", page), nil
		})
		req.Source, req.MaxBytes = "https://example.invalid/notes", 64<<10
		resp := ExecuteWorkerWithClient(context.Background(), c, req)
		if resp.Outcome != OutcomeFetched || resp.Title != "Harbour notes" {
			t.Errorf("shape %q, capture %q: %s, title %q, %s", req.Shape, req.Capture, resp.Outcome, resp.Title, resp.Error)
		}
		if req.Shape == "page" && req.Capture == "" && strings.Contains(string(resp.Files[0].Content), "Harbour notes") {
			t.Errorf("the title is in the text of the page: %q", resp.Files[0].Content)
		}
	}
}

// What a driver gives as the title is the page's words, and is held to the same form.
func TestADriversTitleIsHeldToOneLine(t *testing.T) {
	resp := WorkerResponse{Title: " Harbour\n\x1b[31mnotes ", Files: []WorkerFile{{Path: "index", Content: []byte("text")}}}
	got, err := holdDriverResponse(WorkerRequest{Driver: "browser"}, resp, nil)
	if err != nil || got.Title != "Harbour [31mnotes" {
		t.Errorf("title %q, %v", got.Title, err)
	}
}
