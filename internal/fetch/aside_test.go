package fetch

import (
	"strings"
	"testing"

	"golang.org/x/net/html"
)

func TestHTMLToTextReadsAnAsideThatIsPartOfThePage(t *testing.T) {
	const topics = `<h2>Topics</h2><ul><li><a href="/a">Mooring and berths</a></li><li><a href="/b">Tides and weather</a></li></ul>`
	for _, tc := range []struct{ name, body, want string }{
		{"a note in the main part, a sidebar beside it",
			`<aside>Sponsored</aside><main><p>Moor at berth 4.</p><aside>Caution: strong tide.</aside></main><aside>Latest posts</aside>`,
			"Moor at berth 4.\n\nCaution: strong tide.\n"},
		{"the main part is marked by its role",
			`<aside>Sponsored</aside><div role="Main"><p>Moor at berth 4.</p><aside>[1] At high tide.</aside></div>`,
			"Moor at berth 4.\n\n[1] At high tide.\n"},
		{"an article is the main part of a page without one",
			`<article><p>Moor at berth 4.</p><aside>Caution: strong tide.</aside></article><aside>Sponsored</aside>`,
			"Moor at berth 4.\n\nCaution: strong tide.\n"},
		{"main goes before article",
			`<article><p>News</p><aside>Sponsored</aside></article><main><p>Moor at berth 4.</p></main>`,
			"News\n\nMoor at berth 4.\n"},
		{"the aside holds the only article",
			`<header><h1>Harbour releases</h1></header><aside><article>Latest release 7.4</article></aside>`,
			"Harbour releases\n\nLatest release 7.4\n"},
		{"an aside in an aside of the main part",
			`<main><aside><aside>[1] At high tide.</aside></aside></main>`,
			"[1] At high tide.\n"},
		{"a page that marks no main part",
			`<div><p>Moor at berth 4.</p><aside>Notice: the quay closes at <a href="/hours">noon</a>.</aside></div>`,
			"Moor at berth 4.\n\nNotice: the quay closes at noon.\n"},
		{"a list of links on such a page",
			`<div><p>Moor at berth 4.</p></div><aside>` + topics + `</aside>`,
			"Moor at berth 4.\n"},
		{"such a list with words the page keeps from its readers",
			`<p>Moor at berth 4.</p><aside>` + topics + `<p hidden>A draft with more words than the list above has in all its links together.</p></aside>`,
			"Moor at berth 4.\n"},
		{"the same list in the main part",
			`<main><p>Moor at berth 4.</p><aside><a href="/a">Tides</a></aside></main>`,
			"Moor at berth 4.\n\nTides\n"},
		{"what a template holds marks no main part",
			`<template><main></main><article></article></template><p>Moor at berth 4.</p><aside>Caution: strong tide.</aside>`,
			"Moor at berth 4.\n\nCaution: strong tide.\n"},
		{"the note is a block of its own",
			`<main>Moor at berth 4.<aside>Caution</aside>Pay at the office.</main>`,
			"Moor at berth 4.\nCaution\nPay at the office.\n"},
	} {
		if got := HTMLToText("<!doctype html><body>" + tc.body); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

// What a script will build is not there yet, so an <aside> beside an empty shell is no sign of the
// page: the document stays a shell, and its text is that of the shell.
func TestAnAsideBesideAnEmptyShellIsNotThePage(t *testing.T) {
	const app = `<script src="/app.js"></script>`
	sidebar := strings.TrimSpace(strings.Repeat("Harbour news of the week. ", 20))
	aside := `<aside>` + sidebar + `</aside>`
	const links = `<a href="/a">Tides</a> <a href="/b">Berths</a> <a href="/c">Dues</a>`
	linked := `<aside>` + sidebar + links + `</aside>`
	timetable := strings.TrimSpace(strings.Repeat("The ferry leaves at 9:40. ", 20))
	for _, tc := range []struct {
		name, body, want string
		shell            bool
	}{
		{"the script builds the page beside it", `<div id="root"></div>` + aside + app, "\n", true},
		{"the shell says that it is loading", `<div id="root">Loading</div>` + aside + app, "Loading\n", true},
		{"no script builds a page", `<div id="root"></div>` + aside, sidebar + "\n", false},
		{"its links are more than a shell has", `<div id="root"></div>` + linked + app, "\n", false},
		{"the navigation has them", `<nav>` + links + `</nav><div id="root"></div>` + aside + app, "\n", false},
		{"with a word beside such links", `<div id="root">Loading</div>` + linked + app, "Loading\n\n" + sidebar + "Tides Berths Dues\n", false},
		{"no script, and links", `<div id="root"></div>` + linked, sidebar + "Tides Berths Dues\n", false},
		{"the page beside it is there", `<p>` + timetable + `</p>` + aside + app, timetable + "\n\n" + sidebar + "\n", false},
		{"it lies in a marked main part", `<main>` + aside + `</main>` + app, sidebar + "\n", false},
	} {
		body := "<!doctype html><body>" + tc.body
		if got := HTMLToText(body); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
		if counts := CountHTML([]byte(body)); counts.IsThinShell() != tc.shell || counts.VisibleTextBytes != len(strings.TrimSpace(tc.want)) {
			t.Errorf("%s: counts = %+v, want a shell: %v", tc.name, counts, tc.shell)
		}
	}
}

func TestMostlyLinks(t *testing.T) {
	for _, tc := range []struct {
		body string
		want bool
	}{
		{`<aside><a href="/a">abcdefgh</a> i</aside>`, true},
		{`<aside><a href="/a">abc</a> d</aside>`, false}, // three quarters is not more than three quarters
		{`<aside><a href="/a">潮汐と天気の一覧</a> 話題</aside>`, true},
		{`<aside><a name="a">abcdefgh</a> i</aside>`, false}, // an anchor leads nowhere
		{`<aside><nav>Topics of the harbour</nav><a href="/a">Tides</a></aside>`, true},
		{`<aside></aside>`, false},
	} {
		doc, err := html.Parse(strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		if got := mostlyLinks(doc, func(n *html.Node) bool { return isBoilerplateTag(n.Data) }); got != tc.want {
			t.Errorf("%s: mostlyLinks = %v, want %v", tc.body, got, tc.want)
		}
	}
}
