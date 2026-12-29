package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/policy"
	"github.com/tided-io/tided/internal/store"
)

func TestPlainIsCompleteWhenTheBrowserReadTheSameWords(t *testing.T) {
	plain := page("Opening hours\n\nMonday to Friday, nine to five.\n\nClosed on public holidays\n")
	unfinished := page("Opening hours\n\nMonday to Friday, nine to five.\n\nClosed on public holidays\n")
	unfinished.Outcome, unfinished.Reason = fetch.OutcomeIncomplete, fetch.ReasonThinShell
	for _, tc := range []struct {
		name     string
		rendered fetch.WorkerResponse
		err      error
		want     bool
	}{
		{"the same bytes", page("Opening hours\n\nMonday to Friday, nine to five.\n\nClosed on public holidays\n"), nil, true},
		{"another driver's layout of the same words", page("# Opening hours\nMonday to Friday, nine to five.\n- Closed on public holidays\n"), nil, true},
		{"a word more", page("# Opening hours\nMonday to Friday, nine to five.\n- Closed on public holidays\n- Late on Thursday\n"), nil, false},
		{"a line less at the end", page("# Opening hours\nMonday to Friday, nine to five.\n"), nil, false},
		{"a line less at the start", page("Monday to Friday, nine to five.\n- Closed on public holidays\n"), nil, false},
		{"a word it holds once, twice", page("Opening hours\nMonday to Friday, nine to five, nine to five.\n"), nil, false},
		{"part of a word", page("Open\n"), nil, false},
		{"no word at all", page("* * *\n"), nil, false},
		{"the same words in another order", page("Monday to Friday, nine to five.\n\nOpening hours\n\nClosed on public holidays\n"), nil, false},
		{"another number", page("Opening hours\n\nMonday to Friday, nine to six.\n\nClosed on public holidays\n"), nil, false},
		{"a failed browser fetch", fetch.WorkerResponse{}, errors.New("render failed"), false},
		{"a browser that calls the same words incomplete", unfinished, nil, false},
		{"a shell", shell(), nil, false},
	} {
		if got := plainIsComplete(plain, tc.rendered, tc.err, "page"); got != tc.want {
			t.Errorf("%s: plainIsComplete = %v, want %v", tc.name, got, tc.want)
		}
	}
	// A request that names no shape gets the text of the page, which is compared as text.
	if laidOut := page("# Opening hours\nMonday to Friday, nine to five.\n- Closed on public holidays\n"); !plainIsComplete(plain, laidOut, nil, "") {
		t.Error("two layouts of a page's text were compared byte for byte")
	}
	// Without a word to compare, only the same bytes are the same page.
	if !plainIsComplete(page("* * *\n"), page("* * *\n"), nil, "") {
		t.Error("the same bytes were not called the same page")
	}
	if plainIsComplete(page("* * *\n"), page("- - -\n"), nil, "") {
		t.Error("two different pages without a word were called the same page")
	}
	if plainIsComplete(page(" \n"), page(" \n"), nil, "") {
		t.Error("an empty page was called complete")
	}
	// The other shapes keep data, and every byte of it counts.
	table, laidOut := page(`{"rows": [1, 2]}`), page(`{"rows":[1,2]}`)
	if plainIsComplete(table, laidOut, nil, "components") || !plainIsComplete(table, table, nil, "components") {
		t.Error("the components of two readings were not compared byte for byte")
	}
}

func TestPageWords(t *testing.T) {
	for text, want := range map[string]string{
		"":                                     "",
		" two words ":                          "two|words",
		"# Title\n- item 1\n- item 2\n":        "Title|item|1|item|2",
		"tab\tsplit\u00a0nbsp, CR-c049":        "tab|split|nbsp|CR|c049",
		"na\u00efve cafe\u0301":                "na\u00efve|cafe\u0301",
		"\u0939\u093f\u0928\u094d\u0926\u0940": "\u0939\u093f\u0928\u094d\u0926\u0940",
		"東京2026年 Go言語":                         "東|京|2026|年|Go|言|語",
		"ひらくデータ":                               "ひ|ら|く|デ|ー|タ",
		"\u0e17\u0e35\u0e48 \u0e40\u0e1b\u0e34\u0e14": "\u0e17\u0e35\u0e48|\u0e40|\u0e1b\u0e34|\u0e14",
		"\u0ea5\u0eb2\u0ea7":                          "\u0ea5|\u0eb2|\u0ea7",
		"\u1781\u17d2\u1798\u17c2\u179a":              "\u1781\u17d2|\u1798\u17c2|\u179a",
		"\u1019\u103c\u1014\u103a\u1019\u102c":        "\u1019\u103c|\u1014\u103a|\u1019\u102c",
		"서울 시장":                                       "서울|시장",
		"❤️ a\xffb\xfe":                               "a|b",
	} {
		var got []string
		for w := range pageWords([]byte(text)) {
			got = append(got, string(w))
		}
		if strings.Join(got, "|") != want {
			t.Errorf("pageWords(%q) = %q, want %q", text, got, want)
		}
		if n := countWords([]byte(text)); n != len(got) {
			t.Errorf("countWords(%q) = %d, want %d", text, n, len(got))
		}
	}
}

func TestFetchAutoShortPageReadTheSameByAnotherDriverIsComplete(t *testing.T) {
	short := shell()
	short.Files[0].Content = []byte("Opening hours\n\nMonday to Friday, nine to five.\n\nClosed on public holidays\n\nAsk at the desk.\n")
	fx := installAutoFixture(t, []string{"browser", "chrome"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		if req.Driver == "browser" {
			// The same page in this driver's layout, which is shorter in bytes than the plain one.
			return page("Opening hours\nMonday to Friday, nine to five.\nClosed on public holidays\nAsk at the desk.\n"), nil
		}
		return short, nil
	}, nil)
	res, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json")
	if err != nil || res.Outcome != fetch.OutcomeFetched || res.Reason != "" || res.Driver != "http" || res.Next != policy.NextDone {
		t.Fatalf("err=%v outcome=%q reason=%q driver=%q next=%q, want the plain page complete as fetched", err, res.Outcome, res.Reason, res.Driver, res.Next)
	}
	if len(fx.fetches) != 2 || fx.fetches[1].Driver != "browser" {
		t.Fatalf("fetches = %+v, want the plain fetch and the own driver", fx.fetches)
	}
	if note := res.Hops[2].Note; !strings.Contains(note, "complete as fetched") {
		t.Fatalf("the browser hop does not say why the plain page was kept: %+v", res.Hops[2])
	}
}

// The words that are gone in the browser can be the note that the page is loading, on a page whose
// script got no further. Such a page is not complete, and a kept module does not remember it as
// read by a browser: the next fetch starts one again.
func TestAPageThatOnlyLostItsLoadingNoteStaysIncomplete(t *testing.T) {
	loading := func() (fetch.WorkerResponse, error) {
		return shortPage("Harbour times\n\nLoading the timetable, please wait\n"), nil
	}
	empty := func(string) (fetch.WorkerResponse, error) { return page("Harbour times\n"), nil }
	installAutoFixture(t, []string{"chrome"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		if req.Driver == "chrome" {
			return empty("chrome")
		}
		return loading()
	}, noRouteProbe)
	res, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json")
	if err != nil || res.Outcome != fetch.OutcomeIncomplete || res.Next != policy.NextStop {
		t.Fatalf("err=%v outcome=%q next=%q, want an incomplete page and no further step", err, res.Outcome, res.Next)
	}
	_, recipe, err, run := runEscalation(t, keptPage("chrome"), store.State{}, 0, loading, empty)
	if err != nil || recipe != nil && recipe.Criteria.Origin == originRenderChecked || len(run.started) != 1 {
		t.Fatalf("a kept page: err=%v recipe=%+v started=%v, want nothing remembered", err, recipe, run.started)
	}
}

// A kept module with an external fallback driver: the driver lays the page out its own way, and
// its reading is the same page all the same. The plain page is kept, and later fetches of it
// start no browser.
func TestRecipeRemembersAPageAnotherDriverReadsTheSame(t *testing.T) {
	plain := func() (fetch.WorkerResponse, error) {
		return shortPage("Opening hours\n\nMonday to Friday, nine to five.\n\nClosed on public holidays\n\nAsk at the desk.\n"), nil
	}
	same := func(string) (fetch.WorkerResponse, error) {
		return page("Opening hours\nMonday to Friday, nine to five.\nClosed on public holidays\nAsk at the desk.\n"), nil
	}
	_, recipe, err, run := runEscalation(t, keptPage("browser"), store.State{}, 0, plain, same)
	if err != nil || recipe == nil || recipe.Driver != "http" || recipe.Criteria.Origin != originRenderChecked || len(run.started) != 1 {
		t.Fatalf("first fetch: err=%v recipe=%+v started=%v, want the plain page kept as checked by a render", err, recipe, run.started)
	}
	_, again, err, run := runEscalation(t, keptPage("browser"), store.State{Recipe: recipe}, 0, plain, same)
	if err != nil || len(run.started) != 0 || again == nil || again.Criteria.Origin != originRenderChecked {
		t.Fatalf("second fetch: err=%v recipe=%+v started=%v, want no browser start", err, again, run.started)
	}
}
