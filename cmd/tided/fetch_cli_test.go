package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	policygate "github.com/tided-io/tided/examples/policy-gate"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/policy"
)

// scheduledFetchFlags is the flag set `tided fetch` has for the scheduled fetch of the store.
func scheduledFetchFlags() *flag.FlagSet {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	fs.String("project", "", "")
	fs.Bool("force", false, "")
	fs.Int("concurrency", 1, "")
	fs.String("shard", "", "")
	fs.Bool("quiet", false, "")
	return fs
}

// An argument that is not a flag is one address to fetch, however it is spelled. Nothing but
// flags of the scheduled form asks for the fetch of the whole store.
func TestFetchReadsAnyAddressAsTheOneShotForm(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		oneShot bool
	}{
		{nil, false},
		{[]string{"-force"}, false},
		{[]string{"-concurrency", "4", "-quiet"}, false},
		{[]string{"-project", "demo", "-shard", "1/4"}, false},
		{[]string{"--project=demo"}, false},
		{[]string{"--"}, false},
		{[]string{"-nosuchflag"}, false},
		{[]string{"https://example.org/x"}, true},
		{[]string{"HTTP://EXAMPLE.org/x"}, true},
		{[]string{"Https://example.org/x"}, true},
		{[]string{"example.org/page"}, true},
		{[]string{"-force", "example.org/page"}, true},
		{[]string{"-concurrency", "4", "example.org"}, true},
		{[]string{"-project", "demo", "ftp://example.org/file"}, true},
		{[]string{"--", "-odd-name.example"}, true},
		{[]string{"-json"}, true},
		{[]string{"-auto"}, true},
		{[]string{"-shape=raw"}, true},
	} {
		if got := fetchIsOneShot(tc.args, scheduledFetchFlags()); got != tc.oneShot {
			t.Errorf("fetch %q: one-shot = %v, want %v", tc.args, got, tc.oneShot)
		}
	}
}

func TestSplitFetchArgsKeepsAFlagWithItsValue(t *testing.T) {
	fs, _ := newOneShotFlags(&bytes.Buffer{})
	pos, flags := splitFetchArgs(fs, []string{"-shape", "raw", "https://example.org/x", "-json", "-out", "page.txt", "--", "-extra"})
	if strings.Join(pos, "|") != "https://example.org/x|-extra" || strings.Join(flags, "|") != "-shape|raw|-json|-out|page.txt" {
		t.Fatalf("positional=%q flags=%q", pos, flags)
	}
}

// runOneShot runs the command and reads stdout as at most one JSON object.
func runOneShot(t *testing.T, args ...string) (res fetchResult, stdout string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	err = runFetchOneShot(args, &out, &errOut)
	if out.Len() > 0 {
		dec := json.NewDecoder(bytes.NewReader(out.Bytes()))
		if jerr := dec.Decode(&res); jerr != nil {
			return res, out.String(), err
		}
		if dec.More() {
			t.Fatalf("%q: stdout holds more than one JSON object:\n%s", args, out.String())
		}
	}
	return res, out.String(), err
}

// With -json every refusal is one JSON object: failed_config, a reason, the error text and
// next=fix_config. It is made before any request.
func TestFetchJSONAnswersEveryRefusalAsData(t *testing.T) {
	fx := installAutoFixture(t, []string{"chrome"}, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return page("A full page of kept text."), nil
	}, nil)
	t.Setenv("TIDED_GRAPHULA_BIN", "none")
	dir := t.TempDir()
	notADir := filepath.Join(dir, "file")
	if err := os.WriteFile(notADir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	graph := filepath.Join(dir, "fetch-escalation.graphula.json")
	if err := os.WriteFile(graph, policygate.FetchEscalationGraph, 0o600); err != nil {
		t.Fatal(err)
	}
	const src = "https://example.org/x"
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"no address", []string{"-json"}},
		{"two addresses", []string{src, "https://example.org/y", "-json"}},
		{"a flag the command does not have", []string{src, "-json", "-nosuchflag"}},
		{"a flag value of the wrong kind", []string{src, "-json", "-max-bytes", "many"}},
		{"a render wait over the limit", []string{src, "-json", "-render-wait", "10m"}},
		{"a header from an unset variable", []string{src, "-json", "-header-env", "Authorization=TIDED_TEST_UNSET_VARIABLE"}},
		{"-auto beside a driver", []string{src, "-json", "-auto", "-driver", "cdp"}},
		{"-graph without -auto", []string{src, "-json", "-graph", graph}},
		{"a graph file that is absent", []string{src, "-json", "-auto", "-graph", filepath.Join(dir, "absent.json")}},
		{"a graph with no graphula binary", []string{src, "-json", "-auto", "-graph", graph}},
		{"an output path under a file", []string{src, "-json", "-out", filepath.Join(notADir, "page.txt")}},
		{"a screenshot path under a file", []string{src, "-json", "-screenshot-out", filepath.Join(notADir, "shot.png")}},
	} {
		res, stdout, err := runOneShot(t, tc.args...)
		if err == nil {
			t.Errorf("%s: the command succeeded", tc.name)
			continue
		}
		if res.Outcome != fetch.OutcomeFailedConfig || res.Reason == "" || res.Next != policy.NextFixConfig || res.Error == "" {
			t.Errorf("%s: err=%v, stdout is not a typed refusal:\n%s", tc.name, err, stdout)
		}
	}
	if len(fx.fetches) != 0 || fx.probes != 0 {
		t.Fatalf("a refused command still fetched: fetches=%d probes=%d", len(fx.fetches), fx.probes)
	}

	// Without -json a refusal writes nothing on stdout.
	if _, stdout, err := runOneShot(t, src, "-render-wait", "10m"); err == nil || stdout != "" {
		t.Fatalf("refusal without -json: err=%v stdout=%q", err, stdout)
	}
	// The graph check names the missing binary.
	if _, _, err := runOneShot(t, src, "-auto", "-graph", graph); !errors.Is(err, policy.ErrGraphulaNotInstalled) {
		t.Fatalf("a graph with no graphula binary: err = %v", err)
	}
}

// An address the fetch refuses is refused as one address, by the worker that would have fetched
// it, with no request made.
func TestFetchRefusesAnAddressThatIsNotAWebAddress(t *testing.T) {
	for _, addr := range []string{"example.invalid/page", "ftp://example.invalid/file", "file:///etc/hosts", "notes.txt"} {
		res, stdout, err := runOneShot(t, addr, "-json")
		if err == nil || res.Outcome != fetch.OutcomeFailedConfig || res.Reason != fetch.ReasonInvalidRequest || res.Next != policy.NextFixConfig {
			t.Errorf("%s: err=%v stdout=%s", addr, err, stdout)
		}
	}
}

// A graph that stops evaluating after the page was requested ends the command as a typed
// failure to correct on this machine. The built-in table does not stand in for it.
func TestFetchAutoTypesAGraphThatFailsAfterTheRequest(t *testing.T) {
	fx := installAutoFixture(t, []string{"cdp"}, func(fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		return fetch.WorkerResponse{}, fetch.ErrorFromResponse(fetch.WorkerResponse{
			Error: "https://example.org/x: status 403", Outcome: fetch.OutcomeFailedPermanent, Reason: fetch.ReasonForbidden, Status: 403,
		})
	}, nil)
	dir := t.TempDir()
	graph := filepath.Join(dir, "fetch-escalation.graphula.json")
	if err := os.WriteFile(graph, policygate.FetchEscalationGraph, 0o600); err != nil {
		t.Fatal(err)
	}
	// The stand-in engine answers the first evaluation, the check before the request, and fails
	// every one after it.
	mark := filepath.Join(dir, "checked")
	script := "#!/bin/sh\ncat >/dev/null\nif [ -e '" + mark + "' ]; then echo 'engine stopped' >&2; exit 3; fi\n: > '" + mark + "'\n" +
		`printf '%s\n' '{"items":[{"id":"fetch","outputs":{"action":{"status":"determined","sym":"adopt_page"}}}]}'` + "\n"
	bin := filepath.Join(dir, "graphula")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TIDED_GRAPHULA_BIN", bin)

	res, stdout, err := runOneShot(t, "https://example.org/x", "-auto", "-json", "-graph", graph)
	if err == nil || res.Outcome != fetch.OutcomeFailedConfig || res.Reason != fetch.ReasonInvalidRequest || res.Next != policy.NextFixConfig {
		t.Fatalf("graph failure after the request: err=%v stdout=%s", err, stdout)
	}
	if !strings.Contains(res.Error, "engine stopped") {
		t.Errorf("the result does not carry the engine's message: %q", res.Error)
	}
	if len(fx.fetches) != 1 || len(res.Hops) != 2 || res.Hops[0].Reason != fetch.ReasonForbidden || res.Hops[1].Step != "decide" {
		t.Fatalf("fetches=%d hops=%+v, want the one fetch and the decision that failed", len(fx.fetches), res.Hops)
	}
}
