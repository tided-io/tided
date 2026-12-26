package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/tided-io/tided/internal/store"
)

func versionsCommand(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("versions", flag.ContinueOnError)
	project := fs.String("project", projectDefault(), "project name")
	limit := fs.Int("limit", 50, "maximum retained versions to list")
	asJSON := fs.Bool("json", false, "output JSON")
	var name string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if name == "" && fs.NArg() > 0 {
		name = fs.Arg(0)
	}
	if name == "" {
		return errors.New("usage: tided versions <module> [-project P] [-limit N] [-json]")
	}
	if _, err := store.Get(*project, name); err != nil {
		return fmt.Errorf("no module %q in project %q", name, *project)
	}
	vers, err := store.ListVersions(*project, name, *limit)
	if err != nil {
		return err
	}
	if *asJSON {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(vers); err != nil {
			return err
		}
		_, err = stdout.Write(buf.Bytes())
		return err
	}
	// The ROBOTS column appears only when a listed version was fetched with a robots.txt check
	// skipped by operator opt-out (DR-011).
	marked := false
	for _, v := range vers {
		marked = marked || v.RobotsPolicy != ""
	}
	w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	header := "VERSION\tCAPTURED AT\tBYTES\tPATHS\tCONTENT ROOT SHA256"
	if marked {
		header += "\tROBOTS"
	}
	fmt.Fprintln(w, header)
	for _, v := range vers {
		ts := "-"
		if !v.CapturedAt.IsZero() {
			ts = v.CapturedAt.UTC().Format(time.RFC3339)
		}
		sha := v.ContentRootSHA256
		if len(sha) > 16 {
			sha = sha[:16]
		}
		line := fmt.Sprintf("%d\t%s\t%d\t%d\t%s", v.Version, ts, v.Bytes, len(v.Paths), sha)
		if marked {
			line += "\t" + robotsColumn(v.RobotsPolicy)
		}
		fmt.Fprintln(w, line)
	}
	return w.Flush()
}

func diffCommand(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("diff", flag.ContinueOnError)
	project := fs.String("project", projectDefault(), "project name")
	relPath := fs.String("path", "", "stored path to diff")
	maxBytes := fs.Int("max-bytes", store.DefaultDiffMaxBytes, "maximum diff bytes to emit")
	asJSON := fs.Bool("json", false, "output JSON")
	var positional []string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			flagArgs = append(flagArgs, args[i])
			if !strings.Contains(args[i], "=") && args[i] != "-json" && args[i] != "--json" && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
			continue
		}
		positional = append(positional, args[i])
	}
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	positional = append(positional, fs.Args()...)
	if len(positional) == 0 {
		return errors.New("usage: tided diff <module> [fromV] [toV] [-project P] [-path P] [-max-bytes N] [-json]")
	}
	name := positional[0]
	var fromV, toV int
	if len(positional) >= 2 {
		v, err := strconv.Atoi(positional[1])
		if err != nil || v <= 0 {
			return fmt.Errorf("invalid from version %q", positional[1])
		}
		fromV = v
	}
	if len(positional) >= 3 {
		v, err := strconv.Atoi(positional[2])
		if err != nil || v <= 0 {
			return fmt.Errorf("invalid to version %q", positional[2])
		}
		toV = v
	}
	if _, err := store.Get(*project, name); err != nil {
		return fmt.Errorf("no module %q in project %q", name, *project)
	}
	res, err := store.DiffVersions(*project, name, fromV, toV, *relPath, *maxBytes)
	if err != nil {
		return err
	}
	if *asJSON {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(res); err != nil {
			return err
		}
		_, err = stdout.Write(buf.Bytes())
		return err
	}
	if res.RobotsPolicy != "" {
		fmt.Fprintf(stdout, "(robots_policy=%s: a compared version was fetched with a robots.txt check skipped)\n", res.RobotsPolicy)
	}
	if res.Binary {
		fmt.Fprintf(stdout, "(binary %s: v%d sha256=%s -> v%d sha256=%s, changed=%v)\n",
			res.Path, res.FromVersion, res.FromSHA256, res.ToVersion, res.ToSHA256, res.Changed)
		return nil
	}
	if !res.Changed {
		fmt.Fprintf(stdout, "(no differences between v%d and v%d for %s)\n", res.FromVersion, res.ToVersion, res.Path)
		return nil
	}
	_, err = io.WriteString(stdout, res.Diff)
	if err == nil && res.Truncated {
		_, err = io.WriteString(stdout, "\n(diff truncated at max-bytes ceiling)\n")
	}
	return err
}

func removalsCommand(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("removals", flag.ContinueOnError)
	project := fs.String("project", projectDefault(), "project name")
	limit := fs.Int("limit", 50, "maximum removal records to list")
	asJSON := fs.Bool("json", false, "output JSON")
	var name string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if name == "" && fs.NArg() > 0 {
		name = fs.Arg(0)
	}
	if name == "" {
		return errors.New("usage: tided removals <module> [-project P] [-limit N] [-json]")
	}
	if _, err := store.Get(*project, name); err != nil {
		return fmt.Errorf("no module %q in project %q", name, *project)
	}
	rems, err := store.ListRemovals(*project, name, *limit)
	if err != nil {
		return err
	}
	if *asJSON {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rems); err != nil {
			return err
		}
		_, err = stdout.Write(buf.Bytes())
		return err
	}
	if len(rems) == 0 {
		fmt.Fprintln(stdout, "(no removals recorded)")
		return nil
	}
	marked := false
	for _, r := range rems {
		marked = marked || r.RobotsPolicy != ""
	}
	w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	header := "VERSION\tDETECTED AT\tKIND\tITEM"
	if marked {
		header = "VERSION\tDETECTED AT\tKIND\tROBOTS\tITEM"
	}
	fmt.Fprintln(w, header)
	for _, r := range rems {
		if marked {
			fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", r.Version, r.DetectedAt, r.Kind, robotsColumn(r.RobotsPolicy), r.Item)
			continue
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\n", r.Version, r.DetectedAt, r.Kind, r.Item)
	}
	return w.Flush()
}

// robotsColumn renders a robots policy for a table: the mark when set, "enforced" otherwise.
func robotsColumn(policy string) string {
	if policy == "" {
		return "enforced"
	}
	return policy
}
