package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/tided-io/tided/internal/store"
	"github.com/tided-io/tided/internal/upkeep"
)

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
