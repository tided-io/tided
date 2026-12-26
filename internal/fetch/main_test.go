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
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "fetch-worker" {
		os.Exit(serveAsFetchWorker(os.Args[2:]))
	}
	os.Exit(m.Run())
}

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
