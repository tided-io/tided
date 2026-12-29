package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/tided-io/tided/internal/store"
	"github.com/tided-io/tided/internal/upkeep"
)

// upkeepStopWait is how long a daemon that stops waits for a reference upkeep pass to finish
// what it is writing. A service manager ends a program that takes longer to stop than it allows.
const upkeepStopWait = 10 * time.Second

// upkeepSlow is how long an upkeep pass runs before the daemon says that it is still waiting.
const upkeepSlow = 5 * time.Minute

// upkeepRunner runs the reference upkeep of a daemon beside its fetches, one pass at a time. A
// pass reads files in folders the keeper does not own, and opening one can wait without end: for
// a permission a person has to give, or for a cloud folder to bring the file back. No fetch waits
// for it.
type upkeepRunner struct {
	pass  func() error
	log   io.Writer
	turn  chan struct{} // holds a token while a pass runs
	last  string        // what the pass before failed with; belongs to the pass that runs
	began time.Time     // when the running pass started; belongs to the daemon's loop, as told does
	told  bool          // whether the running pass has been reported as slow
	slow  time.Duration
}

func newUpkeepRunner(pass func() error, log io.Writer) *upkeepRunner {
	return &upkeepRunner{pass: pass, log: log, turn: make(chan struct{}, 1), slow: upkeepSlow}
}

// start begins a pass and returns at once. While the pass before is still running it begins none.
func (u *upkeepRunner) start() {
	select {
	case u.turn <- struct{}{}:
	default:
		if !u.told && time.Since(u.began) > u.slow {
			u.told = true
			fmt.Fprintf(u.log, "upkeep: the pass that began at %s is still running; it may be waiting for a file to open\n", u.began.UTC().Format(time.RFC3339))
		}
		return
	}
	u.began, u.told = time.Now(), false
	go func() {
		defer func() { <-u.turn }()
		failed := ""
		if err := u.pass(); err != nil {
			failed = err.Error()
		}
		// The same fault in passes that follow each other is written once.
		if failed != "" && failed != u.last {
			fmt.Fprintln(u.log, "upkeep:", failed)
		}
		u.last = failed
	}()
}

// stop waits for the running pass, at most for the time given, and lets no other pass begin.
func (u *upkeepRunner) stop(limit time.Duration) {
	select {
	case u.turn <- struct{}{}:
	case <-time.After(limit):
	}
}

func upkeepWorkerCommand() error {
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if err != nil {
		return fmt.Errorf("read request: %w", err)
	}
	var req upkeep.ArticleWorkerRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return fmt.Errorf("decode request: %w", err)
	}
	resp := upkeep.ExecuteArticleWorker(context.Background(), req)
	out, err := json.Marshal(resp)
	if err != nil {
		return fmt.Errorf("encode response: %w", err)
	}
	_, err = os.Stdout.Write(out)
	return err
}

func upkeepCommand(args []string) error {
	upkeep.UseIsolatedWorker("")
	if len(args) == 0 {
		return errors.New("use register, check, status, pause, resume or list")
	}
	op := args[0]
	fs := flag.NewFlagSet("upkeep "+op, flag.ContinueOnError)
	manifest := fs.String("manifest", "", "explicit connection.json path")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected upkeep argument")
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if op == "list" {
		jobs, err := upkeep.List(store.Root())
		if err != nil {
			return err
		}
		return enc.Encode(jobs)
	}
	if *manifest == "" {
		return errors.New("-manifest is required")
	}
	if op == "register" {
		if err := upkeep.Register(store.Root(), *manifest); err != nil {
			return err
		}
		status, checkErr := upkeep.Operate(*manifest, "check")
		if started, pid, err := ensureDaemon(""); err != nil {
			return err
		} else if started {
			fmt.Fprintf(os.Stderr, "daemon: started (pid %d, store %s)\n", pid, store.Root())
		}
		if err := enc.Encode(status); err != nil {
			return err
		}
		return checkErr
	}
	switch op {
	case "check", "status", "pause", "resume":
	default:
		return fmt.Errorf("unknown upkeep operation %q", op)
	}
	status, err := upkeep.Operate(*manifest, op)
	if status.Schema != "" {
		if e := enc.Encode(status); e != nil {
			return e
		}
	}
	return err
}
