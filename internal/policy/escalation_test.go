package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	policygate "github.com/tided-io/tided/examples/policy-gate"
	"github.com/tided-io/tided/internal/fetch"
)

// graphExpr is the subset of graphula/v1 the shipped fetch escalation graph uses.
type graphExpr struct {
	Op      string      `json:"op"`
	Name    string      `json:"name"`
	Value   string      `json:"value"`
	Cmp     string      `json:"cmp"`
	Missing string      `json:"missing"`
	Args    []graphExpr `json:"args"`
	LHS     *graphExpr  `json:"lhs"`
	RHS     *graphExpr  `json:"rhs"`
	Cases   []struct {
		Name string    `json:"name"`
		Cond graphExpr `json:"cond"`
		Then graphExpr `json:"then"`
	} `json:"cases"`
	Default *graphExpr `json:"default"`
}

type graphDoc struct {
	Circumstances []struct {
		Name   string   `json:"name"`
		Values []string `json:"values"`
	} `json:"circumstances"`
	Nodes []struct {
		ID   string    `json:"id"`
		Expr graphExpr `json:"expr"`
	} `json:"nodes"`
}

// tri is a three-valued truth: a comparison on a missing parameter is unknown.
type tri int

const (
	triFalse tri = iota
	triTrue
	triUnknown
)

func evalCond(t *testing.T, e graphExpr, row FeatureRow) tri {
	t.Helper()
	switch e.Op {
	case "circumstance_eq":
		if row.Circumstances[e.Name] == e.Value {
			return triTrue
		}
		return triFalse
	case "param_missing":
		if row.Params[e.Name] == nil {
			return triTrue
		}
		return triFalse
	case "cmp":
		if e.LHS == nil || e.RHS == nil || e.LHS.Op != "param" || e.RHS.Op != "const" || e.Cmp != ">=" {
			t.Fatalf("graph uses a comparison this test does not model: %+v", e)
		}
		v := row.Params[e.LHS.Name]
		if v == nil {
			return triUnknown
		}
		got, err1 := strconv.Atoi(*v)
		want, err2 := strconv.Atoi(e.RHS.Value)
		if err1 != nil || err2 != nil {
			t.Fatalf("non-integer comparison: %q >= %q", *v, e.RHS.Value)
		}
		if got >= want {
			return triTrue
		}
		return triFalse
	case "or":
		out := triFalse
		for _, a := range e.Args {
			switch evalCond(t, a, row) {
			case triTrue:
				return triTrue
			case triUnknown:
				out = triUnknown
			}
		}
		return out
	case "and":
		out := triTrue
		for _, a := range e.Args {
			switch evalCond(t, a, row) {
			case triFalse:
				return triFalse
			case triUnknown:
				out = triUnknown
			}
		}
		return out
	}
	t.Fatalf("graph uses an operator this test does not model: %q", e.Op)
	return triUnknown
}

func evalThen(t *testing.T, e graphExpr) Decision {
	t.Helper()
	switch e.Op {
	case "sym":
		return Decision{Action: e.Value}
	case "unresolved":
		return Decision{Missing: e.Missing}
	}
	t.Fatalf("graph uses a result this test does not model: %q", e.Op)
	return Decision{}
}

// evalGraph evaluates the action node the way graphula's first_match does for this graph.
func evalGraph(t *testing.T, doc graphDoc, row FeatureRow) Decision {
	t.Helper()
	for _, n := range doc.Nodes {
		if n.ID != "action" {
			continue
		}
		if n.Expr.Op != "first_match" || n.Expr.Default == nil {
			t.Fatalf("action node is not a first_match with a default")
		}
		for _, c := range n.Expr.Cases {
			switch evalCond(t, c.Cond, row) {
			case triTrue:
				return evalThen(t, c.Then)
			case triUnknown:
				t.Fatalf("case %q is unknown for row %+v: the graph must guard a comparison with param_missing", c.Name, row)
			}
		}
		return evalThen(t, *n.Expr.Default)
	}
	t.Fatal("graph has no action node")
	return Decision{}
}

func loadShippedGraph(t *testing.T) graphDoc {
	t.Helper()
	var doc graphDoc
	if err := json.Unmarshal(policygate.FetchEscalationGraph, &doc); err != nil {
		t.Fatalf("decode shipped graph: %v", err)
	}
	return doc
}

func circumstanceValues(t *testing.T, doc graphDoc, name string) []string {
	t.Helper()
	for _, c := range doc.Circumstances {
		if c.Name == name {
			return c.Values
		}
	}
	t.Fatalf("graph declares no circumstance %q", name)
	return nil
}

// allSituations is the cross product of every declared circumstance value with observed and
// unobserved counts.
func allSituations(t *testing.T, doc graphDoc) []FetchSituation {
	t.Helper()
	counts := func(vals ...int) []*int {
		out := []*int{nil}
		for _, v := range vals {
			v := v
			out = append(out, &v)
		}
		return out
	}
	var out []FetchSituation
	for _, outcome := range circumstanceValues(t, doc, "fetch_outcome") {
		for _, reason := range circumstanceValues(t, doc, "fetch_reason") {
			for _, robots := range circumstanceValues(t, doc, "robots_outcome") {
				for _, browser := range [][2]bool{{false, false}, {true, false}, {false, true}, {true, true}} {
					for _, feeds := range counts(0, 1) {
						for _, sitemaps := range counts(0, 2) {
							s := FetchSituation{Outcome: outcome, Reason: reason, RobotsOutcome: robots, BrowserAvailable: browser[0], BrowserTried: browser[1], FeedCount: feeds, SitemapCount: sitemaps}
							if reason == "none" {
								s.Reason = ""
							}
							out = append(out, s)
						}
					}
				}
			}
		}
	}
	return out
}

func describe(s FetchSituation) string {
	show := func(v *int) string {
		if v == nil {
			return "null"
		}
		return strconv.Itoa(*v)
	}
	return fmt.Sprintf("outcome=%s reason=%s robots=%s browser=%v tried=%v feeds=%s sitemaps=%s",
		s.Outcome, s.Reason, s.RobotsOutcome, s.BrowserAvailable, s.BrowserTried, show(s.FeedCount), show(s.SitemapCount))
}

func TestFetchReasonVocabularyMatchesGraph(t *testing.T) {
	doc := loadShippedGraph(t)
	declared := map[string]bool{}
	for _, v := range circumstanceValues(t, doc, "fetch_reason") {
		declared[v] = true
	}
	for _, r := range fetch.Reasons {
		if !declared[r] {
			t.Errorf("graph does not declare fetch_reason %q", r)
		}
		delete(declared, r)
	}
	delete(declared, "none")
	delete(declared, "unknown")
	for extra := range declared {
		t.Errorf("graph declares fetch_reason %q that the fetcher never reports", extra)
	}
	for _, o := range []string{
		fetch.OutcomeFetched, fetch.OutcomeUnchanged, fetch.OutcomeIncomplete,
		fetch.OutcomeFailedRetryable, fetch.OutcomeFailedPermanent, fetch.OutcomeFailedConfig,
	} {
		found := false
		for _, v := range circumstanceValues(t, doc, "fetch_outcome") {
			found = found || v == o
		}
		if !found {
			t.Errorf("graph does not declare fetch_outcome %q", o)
		}
	}
}

// TestDecisionTableMirrorsShippedGraph holds the Go table equal to the shipped graph on every
// situation the graph's declared inputs can express.
func TestDecisionTableMirrorsShippedGraph(t *testing.T) {
	doc := loadShippedGraph(t)
	situations := allSituations(t, doc)
	if len(situations) < 10000 {
		t.Fatalf("cross product is %d rows; the graph's declared values look truncated", len(situations))
	}
	seen := map[string]int{}
	for _, s := range situations {
		want := evalGraph(t, doc, s.FeatureRow("x"))
		got := DecideFetchEscalation(s)
		if got.Action != want.Action || got.Missing != want.Missing {
			t.Fatalf("%s: table says action=%q missing=%q, graph says action=%q missing=%q",
				describe(s), got.Action, got.Missing, want.Action, want.Missing)
		}
		if got.By != DecidedByTable {
			t.Fatalf("table decision carries by=%q", got.By)
		}
		seen[got.Action+got.Missing]++
	}
	for _, a := range []string{
		ActionAdoptPage, ActionStopRobots, ActionInspectRobots, ActionRelocate, ActionBackoff,
		ActionStopRefused, ActionAdoptNonHTML, ActionFixConfig, ActionEscalateBrowser, ActionAdoptFeed,
		ActionRunSurface, ActionInstallBrowser, ActionKeepResult, "feed_count", "sitemap_count",
	} {
		if seen[a] == 0 {
			t.Errorf("no situation reaches %q: the case is dead or the cross product misses it", a)
		}
	}
}

// TestDecisionTableMatchesRealGraphula runs the same rows through an operator-supplied graphula
// binary. It is skipped unless TIDED_REAL_GRAPHULA_BIN names one.
func TestDecisionTableMatchesRealGraphula(t *testing.T) {
	bin := os.Getenv("TIDED_REAL_GRAPHULA_BIN")
	if bin == "" {
		t.Skip("TIDED_REAL_GRAPHULA_BIN not set")
	}
	t.Setenv("TIDED_GRAPHULA_BIN", bin)
	graphPath := filepath.Join(t.TempDir(), "fetch-escalation.graphula.json")
	if err := os.WriteFile(graphPath, policygate.FetchEscalationGraph, 0o600); err != nil {
		t.Fatal(err)
	}
	situations := allSituations(t, loadShippedGraph(t))
	const chunk = 2000
	for start := 0; start < len(situations); start += chunk {
		end := start + chunk
		if end > len(situations) {
			end = len(situations)
		}
		rows := make([]FeatureRow, 0, end-start)
		for i := start; i < end; i++ {
			rows = append(rows, situations[i].FeatureRow(strconv.Itoa(i)))
		}
		out, err := RunBatch(context.Background(), GateOptions{GraphPath: graphPath, Outputs: []string{"action"}}, rows)
		if err != nil {
			t.Fatalf("graphula batch: %v", err)
		}
		var doc gateBatchDoc
		if err := json.Unmarshal(out, &doc); err != nil {
			t.Fatalf("decode graphula output: %v", err)
		}
		if len(doc.Items) != len(rows) {
			t.Fatalf("graphula returned %d items for %d rows", len(doc.Items), len(rows))
		}
		for _, it := range doc.Items {
			i, err := strconv.Atoi(it.ID)
			if err != nil {
				t.Fatalf("unexpected item id %q", it.ID)
			}
			res := it.Outputs["action"]
			got := DecideFetchEscalation(situations[i])
			if res.Sym != got.Action || res.Missing != got.Missing {
				t.Fatalf("%s: table says action=%q missing=%q, graphula says %+v", describe(situations[i]), got.Action, got.Missing, res)
			}
		}
	}

	// The single-row gate call the fetch command uses returns the same answer, marked by=graph.
	s := FetchSituation{Outcome: fetch.OutcomeIncomplete, Reason: fetch.ReasonThinShell, BrowserAvailable: true}
	d, err := GateFetchEscalation(context.Background(), "", policygate.FetchEscalationGraph, s)
	if err != nil || d.Action != ActionEscalateBrowser || d.By != DecidedByGraph {
		t.Fatalf("GateFetchEscalation = %+v, %v", d, err)
	}
}

func TestGateFetchEscalationWithoutGraphula(t *testing.T) {
	t.Setenv("TIDED_GRAPHULA_BIN", "none")
	_, err := GateFetchEscalation(context.Background(), "", policygate.FetchEscalationGraph, FetchSituation{Outcome: fetch.OutcomeIncomplete})
	if err != ErrGraphulaNotInstalled {
		t.Fatalf("err = %v, want ErrGraphulaNotInstalled", err)
	}
}

func TestNextStep(t *testing.T) {
	one := 1
	zero := 0
	for _, tc := range []struct {
		name       string
		s          FetchSituation
		ct         string
		drivers    []string
		afterProbe bool
		want       string
	}{
		{"clean", FetchSituation{Outcome: fetch.OutcomeFetched}, "text/html", nil, false, NextDone},
		{"304", FetchSituation{Outcome: fetch.OutcomeUnchanged}, "", nil, false, NextDone},
		{"thin shell, built-in browser", FetchSituation{Outcome: fetch.OutcomeIncomplete, Reason: fetch.ReasonThinShell, BrowserAvailable: true}, "text/html", []string{"chrome", "cdp"}, false, NextRender},
		{"thin shell, external driver", FetchSituation{Outcome: fetch.OutcomeIncomplete, Reason: fetch.ReasonThinShell, BrowserAvailable: true}, "text/html", []string{"cdp"}, false, "driver:cdp"},
		{"thin shell, no browser, not probed", FetchSituation{Outcome: fetch.OutcomeIncomplete, Reason: fetch.ReasonThinShell}, "text/html", nil, false, NextAuto},
		{"thin shell, no browser, feed found", FetchSituation{Outcome: fetch.OutcomeIncomplete, Reason: fetch.ReasonThinShell, FeedCount: &one, SitemapCount: &zero}, "text/html", nil, true, NextDiscoverSurface},
		{"thin shell, no browser, nothing found", FetchSituation{Outcome: fetch.OutcomeIncomplete, Reason: fetch.ReasonThinShell, FeedCount: &zero, SitemapCount: &zero}, "text/html", nil, true, NextFixConfig},
		{"thin shell, browser added nothing", FetchSituation{Outcome: fetch.OutcomeIncomplete, Reason: fetch.ReasonThinShell, BrowserAvailable: true, BrowserTried: true, FeedCount: &zero, SitemapCount: &zero}, "text/html", nil, true, NextStop},
		{"403 again from the browser", FetchSituation{Outcome: fetch.OutcomeFailedPermanent, Reason: fetch.ReasonForbidden, BrowserAvailable: true, BrowserTried: true, FeedCount: &zero, SitemapCount: &zero}, "", nil, true, NextStop},
		{"403 from the browser, sitemap found", FetchSituation{Outcome: fetch.OutcomeFailedPermanent, Reason: fetch.ReasonForbidden, BrowserAvailable: true, BrowserTried: true, FeedCount: &zero, SitemapCount: &one}, "", nil, true, NextDiscoverSurface},
		{"403 with a browser that can answer", FetchSituation{Outcome: fetch.OutcomeFailedPermanent, Reason: fetch.ReasonForbidden, BrowserAvailable: true}, "", []string{"cdp"}, false, "driver:cdp"},
		{"403 with no browser that can answer, not probed", FetchSituation{Outcome: fetch.OutcomeFailedPermanent, Reason: fetch.ReasonForbidden}, "", nil, false, NextAuto},
		{"403 with no browser that can answer, nothing found", FetchSituation{Outcome: fetch.OutcomeFailedPermanent, Reason: fetch.ReasonForbidden, FeedCount: &zero, SitemapCount: &zero}, "", nil, true, NextStop},
		{"403 with no browser that can answer, feed found", FetchSituation{Outcome: fetch.OutcomeFailedPermanent, Reason: fetch.ReasonForbidden, FeedCount: &one, SitemapCount: &zero}, "", nil, true, NextDiscoverSurface},
		{"403 from a browser driver, not probed", FetchSituation{Outcome: fetch.OutcomeFailedPermanent, Reason: fetch.ReasonForbidden, BrowserAvailable: true, BrowserTried: true}, "", nil, false, NextStop},
		{"404", FetchSituation{Outcome: fetch.OutcomeFailedPermanent, Reason: fetch.ReasonNotFound, BrowserAvailable: true}, "", []string{"chrome"}, false, NextRelocate},
		{"429", FetchSituation{Outcome: fetch.OutcomeFailedRetryable, Reason: fetch.ReasonRateLimited, BrowserAvailable: true}, "", []string{"chrome"}, false, NextWait},
		{"503", FetchSituation{Outcome: fetch.OutcomeFailedRetryable, Reason: fetch.ReasonServerError}, "", nil, false, NextRetry},
		{"unclassified", FetchSituation{Outcome: fetch.OutcomeFailedRetryable, Reason: fetch.ReasonUnclassified}, "", nil, false, NextRetry},
		{"robots disallow", FetchSituation{Outcome: fetch.OutcomeFailedPermanent, Reason: fetch.ReasonRobotsDisallow, BrowserAvailable: true}, "", []string{"chrome"}, false, NextStop},
		{"robots unreachable", FetchSituation{Outcome: fetch.OutcomeFailedPermanent, Reason: fetch.ReasonRobotsUnreach, BrowserAvailable: true}, "", []string{"chrome"}, false, NextStop},
		{"robots unreachable for now", FetchSituation{Outcome: fetch.OutcomeFailedRetryable, Reason: fetch.ReasonRobotsUnreach, BrowserAvailable: true}, "", []string{"chrome"}, false, NextRetry},
		{"401", FetchSituation{Outcome: fetch.OutcomeFailedPermanent, Reason: fetch.ReasonAuthRequired, BrowserAvailable: true}, "", []string{"chrome"}, false, NextStop},
		{"pdf", FetchSituation{Outcome: fetch.OutcomeIncomplete, Reason: fetch.ReasonContentMismatch}, "application/pdf", nil, false, NextReaderPDF},
		{"other bytes", FetchSituation{Outcome: fetch.OutcomeIncomplete, Reason: fetch.ReasonContentMismatch}, "application/zip", nil, false, NextReshapeRaw},
		{"no browser installed", FetchSituation{Outcome: fetch.OutcomeFailedConfig, Reason: fetch.ReasonNoBrowser}, "", nil, false, NextFixConfig},
		{"blocked host", FetchSituation{Outcome: fetch.OutcomeFailedConfig, Reason: fetch.ReasonBlockedHost}, "", nil, false, NextFixConfig},
	} {
		d := DecideFetchEscalation(tc.s)
		if got := NextStep(d, tc.s, tc.ct, tc.drivers, tc.afterProbe); got != tc.want {
			t.Errorf("%s: next = %q, want %q (decision %+v)", tc.name, got, tc.want, d)
		}
	}
	// An action from a custom graph that this binary does not know is reported as stop.
	if got := NextStep(Decision{Action: "custom_step", By: DecidedByGraph}, FetchSituation{}, "", nil, false); got != NextStop {
		t.Errorf("unknown action: next = %q, want stop", got)
	}
	// A custom graph that adopts a fetch that failed is reported as stop, beside the failure.
	failed := FetchSituation{Outcome: fetch.OutcomeFailedPermanent, Reason: fetch.ReasonNotFound}
	if got := NextStep(Decision{Action: ActionAdoptPage, By: DecidedByGraph}, failed, "", nil, false); got != NextStop {
		t.Errorf("adopt_page on a failed fetch: next = %q, want stop", got)
	}
}
