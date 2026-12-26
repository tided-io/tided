package policy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	policygate "github.com/tided-io/tided/examples/policy-gate"
	"github.com/tided-io/tided/internal/fetch"
)

// stubGraphula installs a stand-in graphula binary that answers every batch with one fixed
// document, or fails when the document is empty.
func stubGraphula(t *testing.T, document string) {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "answer.json")
	if err := os.WriteFile(out, []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncat >/dev/null\nif [ ! -s '" + out + "' ]; then echo 'graph does not evaluate' >&2; exit 3; fi\ncat '" + out + "'\n"
	bin := filepath.Join(dir, "graphula")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TIDED_GRAPHULA_BIN", bin)
}

func shippedGraphFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fetch-escalation.graphula.json")
	if err := os.WriteFile(p, policygate.FetchEscalationGraph, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadGraphSpecWantsASmallRegularFile(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadGraphSpec(filepath.Join(dir, "absent.json")); err == nil {
		t.Error("a path with no file was accepted")
	}
	if _, err := LoadGraphSpec(dir); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Errorf("a directory: err = %v, want a regular-file refusal", err)
	}
	big := filepath.Join(dir, "big.json")
	header := `{"schema":"graphula/v1","id":"big","pad":"`
	body := header + strings.Repeat("x", MaxGraphBytes) + `"}`
	if err := os.WriteFile(big, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadGraphSpec(big); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("a graph over the cap: err = %v, want a size refusal", err)
	}
	if spec, err := LoadGraphSpec(shippedGraphFile(t)); err != nil || spec.ID == "" {
		t.Errorf("the shipped graph: spec=%+v err=%v", spec, err)
	}
}

// A decision is printed and returned as data. Whatever a graph's output holds, only a lowercase
// symbol is carried into one.
func TestGraphOutputIsHeldToSymbols(t *testing.T) {
	graph := shippedGraphFile(t)
	sit := FetchSituation{Outcome: fetch.OutcomeIncomplete, Reason: fetch.ReasonThinShell}
	for _, tc := range []struct {
		name, doc string
		wantErr   bool
		want      Decision
	}{
		{"an action of the shipped graph", `{"items":[{"id":"fetch","outputs":{"action":{"status":"determined","sym":"escalate_browser"}}}]}`, false, Decision{Action: "escalate_browser", By: DecidedByGraph}},
		{"an action only a custom graph has", `{"items":[{"id":"fetch","outputs":{"action":{"status":"determined","sym":"ask_the_operator"}}}]}`, false, Decision{Action: "ask_the_operator", By: DecidedByGraph}},
		{"a named missing input", `{"items":[{"id":"fetch","outputs":{"action":{"status":"unresolved","missing":"feed_count"}}}]}`, false, Decision{Missing: "feed_count", By: DecidedByGraph}},
		{"an action with terminal control bytes", `{"items":[{"id":"fetch","outputs":{"action":{"status":"determined","sym":"\u001b[2Jadopt_page"}}}]}`, true, Decision{}},
		{"an action that is a sentence", `{"items":[{"id":"fetch","outputs":{"action":{"status":"determined","sym":"Adopt the page"}}}]}`, true, Decision{}},
		{"an action with a line break", `{"items":[{"id":"fetch","outputs":{"action":{"status":"determined","sym":"stop\nnext=done"}}}]}`, true, Decision{}},
		{"an action longer than a symbol", `{"items":[{"id":"fetch","outputs":{"action":{"status":"determined","sym":"` + strings.Repeat("a", 65) + `"}}}]}`, true, Decision{}},
		{"a missing input with control bytes", `{"items":[{"id":"fetch","outputs":{"action":{"status":"unresolved","missing":"feed\u0007count"}}}]}`, true, Decision{}},
	} {
		stubGraphula(t, tc.doc)
		got, err := GateFetchEscalation(context.Background(), graph, nil, sit)
		if tc.wantErr {
			if err == nil {
				t.Errorf("%s: accepted as %+v", tc.name, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s: got %+v, %v; want %+v", tc.name, got, err, tc.want)
		}
	}
}

// What would fail after the page was requested is found before it.
func TestCheckFetchGraphFindsAnUnusableGraphBeforeAnyRequest(t *testing.T) {
	ctx := context.Background()
	graph := shippedGraphFile(t)

	stubGraphula(t, `{"items":[{"id":"fetch","outputs":{"action":{"status":"determined","sym":"adopt_page"}}}]}`)
	if err := CheckFetchGraph(ctx, graph); err != nil {
		t.Fatalf("a graph that evaluates: %v", err)
	}
	if err := CheckFetchGraph(ctx, filepath.Join(t.TempDir(), "absent.json")); err == nil {
		t.Error("a path with no file passed the check")
	}
	notAGraph := filepath.Join(t.TempDir(), "notes.json")
	if err := os.WriteFile(notAGraph, []byte(`{"schema":"something/else","id":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckFetchGraph(ctx, notAGraph); err == nil {
		t.Error("a file of another schema passed the check")
	}

	stubGraphula(t, "") // the engine rejects the graph
	if err := CheckFetchGraph(ctx, graph); err == nil || !strings.Contains(err.Error(), "graph does not evaluate") {
		t.Errorf("a graph the engine rejects: err = %v", err)
	}
	stubGraphula(t, `{"items":[{"id":"fetch","outputs":{"verdict":{"status":"determined","sym":"adopt_page"}}}]}`)
	if err := CheckFetchGraph(ctx, graph); err == nil || !strings.Contains(err.Error(), "no action output") {
		t.Errorf("a graph with no action output: err = %v", err)
	}

	t.Setenv("TIDED_GRAPHULA_BIN", "none")
	if err := CheckFetchGraph(ctx, graph); err == nil || !strings.Contains(err.Error(), "graphula binary") {
		t.Errorf("no graphula binary: err = %v, want it named", err)
	}
}
