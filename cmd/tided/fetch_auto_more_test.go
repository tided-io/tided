package main

import (
	"testing"

	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/policy"
	"github.com/tided-io/tided/internal/store"
)

func TestCarriesMoreCountsTheWordsOfAPage(t *testing.T) {
	plain := "Night market returns\n\nIssue 4411\n"
	for _, tc := range []struct {
		name       string
		prev, next string
		want       bool
	}{
		{"another driver's longer layout of as many words", plain, "# Night market returns\n- Issue 5522\n", false},
		{"the same bytes", plain, plain, false},
		{"a word more", plain, "Night market returns\nIssue 5522\nOpen\n", true},
		{"fewer words in more bytes", plain, "#  Night    market\n\n\n\n----------------------\n", false},
		{"words where there were none", "", "Night market returns\n", true},
		{"words where there were symbols", "* * *\n", "Open\n", true},
		{"more symbols and no word", "* * *\n", "* * * * *\n", true},
		{"as many symbols and no word", "* * *\n", "- - -\n", false},
		{"a sentence more in a script without spaces", "夜市\n", "# 夜市\n週六晚上六點開始。\n", true},
		{"a longer layout in a script without spaces", "夜市週六開始\n", "#  夜市\n\n\n- 週六\n- 開始\n", false},
	} {
		if got := carriesMore(page(tc.prev), page(tc.next), "page"); got != tc.want {
			t.Errorf("%s: carriesMore = %v, want %v", tc.name, got, tc.want)
		}
	}
	// Without the index file the words of every file are counted.
	one := fetch.WorkerResponse{Files: []fetch.WorkerFile{{Path: "a.txt", Content: []byte("one two")}}}
	two := fetch.WorkerResponse{Files: []fetch.WorkerFile{{Path: "a.txt", Content: []byte("one")}, {Path: "b.txt", Content: []byte("two three")}}}
	if !carriesMore(one, two, "") || carriesMore(two, one, "") {
		t.Error("the words of every file were not counted")
	}
	// What the other shapes keep is data, measured in bytes.
	links := page("https://example.org/a\nhttps://example.org/b\n")
	longer := page("https://example.org/timetable/saturday-and-sunday-services\n")
	if !carriesMore(links, longer, "links") || carriesMore(links, longer, "page") {
		t.Error("a list of links was not measured in bytes, or a page's text not in words")
	}
}

// A page that carries a token of its own at every load never reads the same twice. A browser
// that returns as many words in a longer layout has read no more of the page than the plain fetch.
func TestFetchAutoKeepsAnIncompletePageABrowserOnlyLaidOutLonger(t *testing.T) {
	fx := installAutoFixture(t, []string{"browser"}, func(req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		if req.Driver == "browser" {
			return page("# Night market returns\nIssue 5522\n"), nil
		}
		return shortPage("Night market returns\n\nIssue 4411\n"), nil
	}, noRouteProbe)
	res, err, _ := runAutoJSON(t, "https://example.org/x", "-auto", "-json")
	if err != nil || res.Outcome != fetch.OutcomeIncomplete || res.Reason != fetch.ReasonThinShell || res.Driver != "http" || res.Next != policy.NextStop {
		t.Fatalf("err=%v outcome=%q reason=%q driver=%q next=%q, want the plain page kept as incomplete", err, res.Outcome, res.Reason, res.Driver, res.Next)
	}
	if len(fx.fetches) != 2 || fx.fetches[1].Driver != "browser" {
		t.Fatalf("fetches = %+v, want the plain fetch and one browser fetch", fx.fetches)
	}
	if string(res.Files[0].Content) != "Night market returns\n\nIssue 4411\n" {
		t.Fatalf("content = %q, want the plain fetch's page", res.Files[0].Content)
	}
}

// The same for a kept module with a fallback driver: the plain page is kept, and it is not
// recorded as checked by a render, because the browser did not read the same page.
func TestRecipeKeepsThePlainPageWhenAFallbackOnlyLaidItOutLonger(t *testing.T) {
	plain := func() (fetch.WorkerResponse, error) { return shortPage("Night market returns\n\nIssue 4411\n"), nil }
	longer := func(string) (fetch.WorkerResponse, error) { return page("# Night market returns\nIssue 5522\n"), nil }
	resp, recipe, err, run := runEscalation(t, keptPage("browser"), store.State{}, 0, plain, longer)
	if err != nil || recipe == nil || recipe.Driver != "http" || recipe.Criteria.Origin == originRenderChecked || len(run.started) != 1 {
		t.Fatalf("err=%v recipe=%+v started=%v, want the plain page kept and not marked as checked by a render", err, recipe, run.started)
	}
	if string(resp.Files[0].Content) != "Night market returns\n\nIssue 4411\n" {
		t.Fatalf("content = %q, want the plain fetch's page", resp.Files[0].Content)
	}
}
