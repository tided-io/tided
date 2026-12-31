package fetch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"testing"
)

// TestMain lets the test binary stand in for the keeper's own executable. The keeper answers
// robots prechecks, and runs its warm pool, with children of os.Executable(); under `go test`
// that is this binary, so it serves the fetch-worker subcommand exactly as `tided` does.
// The built-in browser's tests start it once more, in Chrome's place.
func TestMain(m *testing.M) {
	if site := os.Getenv(standInSiteEnv); site != "" {
		os.Exit(serveAsChrome(site))
	}
	if len(os.Args) > 1 && os.Args[1] == "fetch-worker" {
		os.Exit(serveAsFetchWorker(os.Args[2:]))
	}
	// No test of this package resolves a real name: one that needs an answer supplies its own, or
	// asks for the real resolver when its host is an address literal.
	realLookupDispatchHost = lookupDispatchHost
	lookupDispatchHost = func(_ context.Context, host string) error {
		return fmt.Errorf("unit tests resolve no names: %s", host)
	}
	os.Exit(m.Run())
}

// realLookupDispatchHost is the resolver the keeper uses outside tests.
var realLookupDispatchHost func(context.Context, string) error

func serveAsFetchWorker(args []string) int {
	for _, a := range args {
		if a == "-pool" || a == "--pool" {
			if err := ServeWorkerPool(context.Background(), os.Stdin, os.Stdout, DefaultPoolSlotConcurrency); err != nil {
				fmt.Fprintln(os.Stderr, "fetch-worker:", err)
				return 1
			}
			return 0
		}
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 2<<20))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fetch-worker: read request:", err)
		return 1
	}
	var req WorkerRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		fmt.Fprintln(os.Stderr, "fetch-worker: decode request:", err)
		return 1
	}
	out, err := json.Marshal(ExecuteWorker(context.Background(), req))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fetch-worker: encode response:", err)
		return 1
	}
	if _, err := os.Stdout.Write(out); err != nil {
		return 1
	}
	return 0
}
