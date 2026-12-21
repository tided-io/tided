package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/corridor"
	"github.com/tided-io/tided/internal/discover"
	"github.com/tided-io/tided/internal/store"
)

func corridorCommand(args []string) error {
	if len(args) == 0 || args[0] != "check" {
		return errors.New("usage: tided corridor check [-project P] [-module M] [-detector auto|headers|sitemap|feed|hub] [-hub-url URL] [-json]")
	}
	fs := flag.NewFlagSet("corridor check", flag.ContinueOnError)
	project := fs.String("project", projectDefault(), "project name")
	module := fs.String("module", "", "optional single module name")
	detector := fs.String("detector", corridor.DetectorAuto, "corridor detector: auto, headers, sitemap, feed, or hub")
	hubURL := fs.String("hub-url", "", "optional sitemap, feed, or hub index URL")
	asJSON := fs.Bool("json", false, "output JSON array")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	var mods []store.Module
	if strings.TrimSpace(*module) != "" {
		m, err := store.Get(*project, *module)
		if err != nil {
			return err
		}
		mods = []store.Module{m}
	} else {
		var err error
		mods, err = store.List(*project)
		if err != nil {
			return err
		}
	}
	results := make([]corridor.Result, 0, len(mods))
	var firstErr error
	for _, m := range mods {
		st := store.GetState(m.Project, m.Name)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		res, err := corridor.CheckModule(ctx, m, st, corridor.Options{
			Detector: *detector,
			HubURL:   *hubURL,
		})
		cancel()
		if err != nil {
			res.Reason = "error: " + err.Error()
			if firstErr == nil {
				firstErr = err
			}
		}
		results = append(results, res)
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		_ = enc.Encode(results)
		return firstErr
	}
	for _, r := range results {
		state := "unchanged"
		if r.Invalidated {
			state = fmt.Sprintf("INVALIDATED (seq=%d)", r.EventSeq)
		}
		fmt.Printf("%s/%s\t[%s]\t%s\t%s\n", r.Project, r.Module, r.Detector, state, r.Reason)
	}
	return firstErr
}

func invalidateCommand(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("invalidate", flag.ContinueOnError)
	project := fs.String("project", projectDefault(), "project name")
	by := fs.String("by", "manual", "causal source tag (e.g. webhook, corridor:sitemap, manual)")
	var modName string
	var flagArgs []string
	for _, a := range args {
		if modName == "" && !strings.HasPrefix(a, "-") {
			modName = a
			continue
		}
		flagArgs = append(flagArgs, a)
	}
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	if modName == "" && fs.NArg() > 0 {
		modName = fs.Arg(0)
	}
	if modName == "" {
		return errors.New("usage: tided invalidate <module> [-project P] [-by REASON]")
	}
	if _, err := store.Get(*project, modName); err != nil {
		return err
	}
	seq, err := store.Invalidate(*project, modName, *by, time.Now().UTC())
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "invalidated %s/%s (by=%s, event_seq=%d)\n", *project, modName, *by, seq)
	return nil
}

// runAutoRelocate invokes bounded read-only relocation recovery when an HTTP fetch hits 404/410
// (DR-007). Never mutates tided.toml; tests may override this hook.
var runAutoRelocate = func(ctx context.Context, targetURL string) (discover.Report, error) {
	sameOrigin := true
	return discover.Execute(ctx, discover.Request{
		Mode:       discover.ModeRelocate,
		SeedURLs:   []string{targetURL},
		MaxPages:   4,
		MaxDepth:   1,
		SameOrigin: &sameOrigin,
		TimeoutMS:  15000,
	})
}

func isNotFoundFetchError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "status 404") || strings.Contains(s, "http 404") ||
		strings.Contains(s, "status 410") || strings.Contains(s, "http 410")
}

func maybeRecordRelocationHint(m store.Module, fetchErr error) {
	if !isNotFoundFetchError(fetchErr) || m.Shape == "folder" || m.Shape == "news" {
		return
	}
	st := store.GetState(m.Project, m.Name)
	if st.RelocationHint != nil && time.Since(st.RelocationHint.CheckedAt) < 15*time.Minute {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rep, err := runAutoRelocate(ctx, m.Source)
	if err != nil || len(rep.RelocationCandidates) == 0 {
		return
	}
	best := rep.RelocationCandidates[0]
	if strings.TrimSpace(best.CandidateURL) == "" {
		return
	}
	_ = store.SetRelocationHint(m.Project, m.Name, &store.RelocationHint{
		SuggestedURL:   best.CandidateURL,
		Score:          best.Score,
		EvidenceSHA256: best.EvidenceSHA256,
		CheckedAt:      time.Now().UTC(),
	})
}
