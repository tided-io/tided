package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/tided-io/tided/internal/charset"
	"github.com/tided-io/tided/internal/pagecomp"
)

// parseCommand implements `tided parse`, a pure offline structural extractor that reads saved
// HTML bytes from one or more files (or stdin) with zero daemon startup and zero network access.
func parseCommand(args []string) error {
	fs := flag.NewFlagSet("parse", flag.ContinueOnError)
	docURL := fs.String("url", "", "document URL used as base for resolving relative references")
	rep := fs.String("representation", pagecomp.RepRawHTML, "input byte representation (http_html, rendered_dom, raw_html)")
	ct := fs.String("content-type", "text/html", "declared MIME content type of the saved bytes")
	only := fs.String("only", "", "comma-separated parser modules to run (all, text, links, controls, frames, scripts, script_syntax, tables, media)")
	noScriptSyntax := fs.Bool("no-script-syntax", false, "disable bounded static JavaScript lexical scan")
	maxComponents := fs.Int("max-components", 0, "override max_components budget (0 = default)")
	maxTextBytes := fs.Int("max-text-bytes", 0, "override max_text_bytes budget (0 = default)")
	jsonl := fs.Bool("jsonl", false, "emit one compact JSON line per input file")
	if err := fs.Parse(args); err != nil {
		return err
	}

	opts := pagecomp.DefaultOptions()
	if strings.TrimSpace(*only) != "" {
		sel, err := pagecomp.ParseModuleSelection([]string{*only})
		if err != nil {
			return err
		}
		opts.Modules = &sel
		opts.StaticScriptSyntax = sel.ScriptSyntax
	}
	if *noScriptSyntax {
		m := *opts.Modules
		m.ScriptSyntax = false
		opts.Modules = &m
		opts.StaticScriptSyntax = false
	}
	if *maxComponents > 0 {
		opts.Budgets.MaxComponents = *maxComponents
	}
	if *maxTextBytes > 0 {
		opts.Budgets.MaxTextBytes = *maxTextBytes
	}

	switch *rep {
	case pagecomp.RepHTTPHTML, pagecomp.RepRenderedDOM, pagecomp.RepRawHTML:
	default:
		return fmt.Errorf("representation %q: want http_html, rendered_dom or raw_html", *rep)
	}

	paths := fs.Args()
	if len(paths) == 0 {
		paths = []string{"-"}
	}
	if len(paths) > 1 && !*jsonl {
		return fmt.Errorf("multiple input files require -jsonl")
	}

	cache := pagecomp.NewCache(256, 32<<20)
	maxRead := int64(opts.Budgets.MaxInputBytes) + 1
	for _, p := range paths {
		var body []byte
		var err error
		if p == "-" {
			body, err = io.ReadAll(io.LimitReader(os.Stdin, maxRead))
		} else {
			f, openErr := os.Open(p)
			if openErr != nil {
				return openErr
			}
			body, err = io.ReadAll(io.LimitReader(f, maxRead))
			_ = f.Close()
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", p, err)
		}
		text, from := charset.ToUTF8(body, *ct)
		doc, _, err := cache.Extract(context.Background(), pagecomp.Input{
			Body:           text,
			DocumentURL:    *docURL,
			ContentType:    *ct,
			Charset:        from,
			Representation: *rep,
		}, opts)
		if err != nil {
			return err
		}
		if err := pagecomp.Validate(doc, text); err != nil {
			return fmt.Errorf("internal span validation failed: %w", err)
		}
		var out []byte
		if *jsonl {
			out, err = doc.MarshalCompact()
		} else {
			out, err = doc.MarshalCanonical()
		}
		if err != nil {
			return err
		}
		if _, err := os.Stdout.Write(out); err != nil {
			return err
		}
	}
	return nil
}
