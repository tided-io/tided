package main

import (
	"fmt"
	"os"
	"testing"
)

// TestMain lets the test binary stand in for the keeper's own executable. The keeper answers
// robots prechecks with a child of os.Executable(); under `go test` that is this binary, so it
// serves the worker subcommands exactly as `tided` does and a test never re-enters the suite.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		var err error
		switch os.Args[1] {
		case "fetch-worker":
			err = fetchWorkerCommand(os.Args[2:])
		case "discover-worker":
			err = discoverWorkerCommand()
		case "news-worker":
			err = newsWorkerCommand()
		case "upkeep-worker":
			err = upkeepWorkerCommand()
		case "daemon":
			main()
		default:
			os.Exit(m.Run())
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, os.Args[1]+":", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}
