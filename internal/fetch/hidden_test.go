package fetch

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestPageTextLeavesOutWhatThePageKeepsFromItsReaders(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"an element marked hidden", `<p>Open at nine.</p><p hidden>Draft: open at noon.</p><p>Closed on Sunday.</p>`, "Open at nine.\n\nClosed on Sunday.\n"},
		{"with everything in it", `<p>Open at nine.</p><div hidden><h2>Draft</h2><div>Noon.</div></div>`, "Open at nine.\n"},
		{"whatever value the mark has", `<p>Open at nine.</p><p hidden="hidden">One.</p><p hidden="false">Two.</p><p HIDDEN>Three.</p>`, "Open at nine.\n"},
		{"beside data that is no script", `<script type="application/ld+json">{"name":"Pier"}</script><p>Open at nine.</p><p hidden>Draft: open at noon.</p>`, "Open at nine.\n"},
		{"not one that find in page opens", `<p>Open at nine.</p><p hidden="until-found">Holidays: open at ten.</p><p hidden="Until-Found">Closed in May.</p>`, "Open at nine.\n\nHolidays: open at ten.\n\nClosed in May.\n"},
		{"not a part that a control names", `<div id="hours" hidden>Open at nine.</div><h3><button aria-controls="menu hours">Hours</button></h3>`, "Open at nine.\n\nHours\n"},
		{"nor one that lies in such a part", `<table id="fares"><tr><td>Adult</td></tr><tr hidden><td>Child</td></tr></table><button aria-controls="fares">All fares</button>`, "Adult\n\nChild\n\nAll fares\n"},
		{"not a part that a link leads to", `<a href="#full">All of it</a><div id="full" hidden>Open at nine.</div>`, "All of it\nOpen at nine.\n"},
		{"nor one a link names behind an address", `<a href="hours.html#full">All of it</a><div id="full" hidden>Open at nine.</div>`, "All of it\nOpen at nine.\n"},
		{"nor one whose name the link writes with escapes", `<a href="#%C3%B6ffnungszeiten">Zeiten</a><div id="öffnungszeiten" hidden>Ab neun.</div>`, "Zeiten\nAb neun.\n"},
		{"nor one whose name is no escape", `<a href="#50%">Half fare</a><div id="50%" hidden>Children.</div>`, "Half fare\nChildren.\n"},
		{"a part whose id nothing names", `<div id="draft" hidden>Open at noon.</div><a href="#hours">Hours</a><p id="hours">Open at nine.</p>`, "Hours\nOpen at nine.\n"},
		{"not a body", `<body hidden><p>Open at nine.</p></body>`, "Open at nine.\n"},
		{"nor a document", `<html hidden><body><p>Open at nine.</p></body></html>`, "Open at nine.\n"},
	} {
		if got := HTMLToText(tc.body); got != tc.want {
			t.Errorf("%s: text = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A script can show what the page marks hidden, so a page that has one keeps all its text.
func TestPageTextKeepsWhatAScriptCanShow(t *testing.T) {
	const answer = "A permit costs 85 dollars."
	for name, body := range map[string]string{
		"a folded answer":       `<h2><button aria-expanded="false">What does a permit cost?</button></h2><div hidden><p>` + answer + `</p></div><script src="/fold.js"></script>`,
		"the panel of a tab":    `<div role="tab">Fees</div><div role="tabpanel" hidden>` + answer + `</div><script type="module" src="/tabs.js"></script>`,
		"a streamed article":    `<div id="B:0"><p>Loading story</p></div><div hidden id="S:0"><article><p>` + answer + `</p></article></div><script>$RC("B:0","S:0")</script>`,
		"a handler on a button": `<button onclick="document.getElementById('fees').hidden=false">Fees</button><p id="fees" hidden>` + answer + `</p>`,
		"a script in a link":    `<a href=" JavaScript:show()">Fees</a><p id="fees" hidden>` + answer + `</p>`,
	} {
		if got := HTMLToText(body); !strings.Contains(got, answer) {
			t.Errorf("%s: text = %q, want %q in it", name, got, answer)
		}
	}
}

// The other shapes keep what the page text leaves out: raw as it was sent, components with the
// mark beside it.
func TestOtherShapesKeepAnElementMarkedHidden(t *testing.T) {
	const doc = `<!doctype html><title>Hours</title><p>Open at nine.</p><p hidden>Draft: open at noon.</p>`
	for shape, wants := range map[string][]string{
		"raw":        {"Draft: open at noon."},
		"components": {"Draft: open at noon.", `"hidden_declared":true`},
	} {
		c, _, _ := newTestClient(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/robots.txt" {
				return textResponse(404, "text/plain", ""), nil
			}
			return textResponse(200, "text/html", doc), nil
		})
		resp := ExecuteWorkerWithClient(context.Background(), c, WorkerRequest{Source: "https://docs.example/hours", Shape: shape})
		if resp.Error != "" || len(resp.Files) == 0 {
			t.Fatalf("%s: error=%q files=%d", shape, resp.Error, len(resp.Files))
		}
		got := strings.ReplaceAll(string(resp.Files[0].Content), `": `, `":`)
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("%s: %q is not in %.600s", shape, want, got)
			}
		}
	}
}
