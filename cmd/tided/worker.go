package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tided-io/tided/internal/charset"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/store"
)

// runFetchWorker runs one HTTP/render fetch inside an isolated `tided fetch-worker`
// subprocess (R-17). Tests in package main may substitute an in-memory worker runner.
var runFetchWorker = func(ctx context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
	return fetch.RunWorker(ctx, "", req)
}

func workerReqForModule(m store.Module, maxBytes int) fetch.WorkerRequest {
	return workerReqForModuleWithState(m, maxBytes, store.State{})
}

func resolveModuleWorkerReq(m store.Module, maxBytes int, st store.State) (fetch.WorkerRequest, error) {
	req := workerReqForModuleWithState(m, maxBytes, st)
	if len(m.HeadersEnv) > 0 {
		hdrs, err := fetch.ResolveHeadersEnv(m.HeadersEnv)
		if err != nil {
			return fetch.WorkerRequest{}, err
		}
		req.Headers = hdrs
	}
	return req, nil
}

func workerReqForModuleWithState(m store.Module, maxBytes int, st store.State) fetch.WorkerRequest {
	eff, _ := effectiveModuleForFetch(m, st)
	req := fetch.WorkerRequest{
		Source:        eff.Source,
		Shape:         eff.Shape,
		MaxBytes:      maxBytes,
		MaxConcurrent: eff.MaxConcurrent,
		MaxPages:      eff.MaxPages,
		Include:       eff.Include,
		Exclude:       eff.Exclude,
		Parsers:       eff.Parsers,
		Driver:        eff.Driver,
		WaitSelector:  eff.WaitSelector,
		Capture:       eff.Capture,
		Tools:         eff.Tools,
		Render:        eff.Render,
		Reader:        eff.Reader,
		ReaderOptions: eff.ReaderOptions,
		KeepRaw:       eff.KeepRaw,
	}
	if d, err := fetch.ValidateRenderWait(eff.RenderWait); err == nil && d > 0 {
		req.RenderWaitMS = int(d.Milliseconds())
		if req.RenderWaitMS == 0 {
			req.RenderWaitMS = 1
		}
	}
	useRender := eff.Render || strings.EqualFold(strings.TrimSpace(eff.Driver), "chrome")
	allowCond := st.Versions > 0 && !useRender && eff.Shape != "pages" &&
		eff.Capture != fetch.CaptureScreenshot &&
		!fetch.HasTool(eff.Tools, fetch.ToolScreenshot) &&
		!fetch.IsExternalDriver(eff.Driver)
	if allowCond {
		req.ETag = st.ETag
		req.LastModified = st.LastModified
	}
	if eff.HostInterval != "" {
		if d, err := time.ParseDuration(eff.HostInterval); err == nil && d > 0 {
			req.HostIntervalMS = d.Milliseconds()
			if req.HostIntervalMS == 0 {
				req.HostIntervalMS = 1
			}
		}
	}
	return req
}

// withoutStaleText returns st without its validators when the stored text of m is in an encoding
// no read can show. A TIDED up to 0.1.0-rc.2 stored a page in one as it came. Asked with a
// validator, its source answers 304 as long as the page stays the same, and that would confirm the
// stored text for good. Without one it sends the page once more.
func withoutStaleText(m store.Module, st store.State) store.State {
	if st.ETag == "" && st.LastModified == "" || m.Shape == "raw" && m.Reader == "" {
		return st
	}
	text, _, err := store.LatestPath(m.Project, m.Name, store.Path)
	if err != nil || utf8.Valid(text) {
		return st
	}
	// What is no text at all, such as a picture, is stored as it came by this TIDED too.
	if _, from := charset.ToUTF8(text, ""); from != "" {
		st.ETag, st.LastModified = "", ""
	}
	return st
}

func workerDedupeKey(m store.Module) string {
	return workerDedupeKeyWithState(m, store.State{})
}

func workerDedupeKeyWithState(m store.Module, st store.State) string {
	eff, _ := effectiveModuleForFetch(m, st)
	hasVer := "0"
	etag, lm := "", ""
	useRender := eff.Render || strings.EqualFold(strings.TrimSpace(eff.Driver), "chrome")
	allowCond := st.Versions > 0 && !useRender && eff.Shape != "pages" &&
		eff.Capture != fetch.CaptureScreenshot &&
		!fetch.HasTool(eff.Tools, fetch.ToolScreenshot) &&
		!fetch.IsExternalDriver(eff.Driver)
	if allowCond {
		hasVer = "1"
		etag = st.ETag
		lm = st.LastModified
	}
	return strings.Join([]string{
		eff.Source,
		eff.Shape,
		fmt.Sprintf("render=%v", eff.Render),
		"driver=" + eff.Driver,
		"render_wait=" + eff.RenderWait,
		"wait_selector=" + eff.WaitSelector,
		"capture=" + eff.Capture,
		"tools=" + strings.Join(canonicalLowerSet(eff.Tools), "\x1f"),
		fmt.Sprintf("max_pages=%d", eff.MaxPages),
		"inc=" + strings.Join(eff.Include, "\x1f"),
		"exc=" + strings.Join(eff.Exclude, "\x1f"),
		"parsers=" + strings.Join(canonicalLowerSet(eff.Parsers), "\x1f"),
		"reader=" + eff.Reader,
		fmt.Sprintf("keep_raw=%v", eff.KeepRaw),
		"reader_opts=" + canonicalJSON(eff.ReaderOptions),
		"headers_env=" + canonicalJSON(eff.HeadersEnv),
		"hasver=" + hasVer,
		"etag=" + etag,
		"lm=" + lm,
	}, "\x00")
}

func canonicalLowerSet(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func canonicalJSON(v any) string {
	if v == nil {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// fetchWorkerCommand implements the isolated `tided fetch-worker` child process (R-17).
// Without -pool, it reads one WorkerRequest JSON object from stdin and emits one WorkerResponse
// on stdout. With -pool, it serves newline-delimited PoolRequest/PoolResponse streams over stdio
// sharing a single polite HTTP/2 Client and compiled 15m robots.txt cache (DR-010).
func fetchWorkerCommand(args []string) error {
	fs := flag.NewFlagSet("fetch-worker", flag.ContinueOnError)
	pool := fs.Bool("pool", false, "serve NDJSON pooled requests over stdin/stdout")
	conc := fs.Int("concurrency", fetch.DefaultPoolSlotConcurrency, "max concurrent in-flight requests in pool mode")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *pool {
		return fetch.ServeWorkerPool(context.Background(), os.Stdin, os.Stdout, *conc)
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 2<<20))
	if err != nil {
		return fmt.Errorf("read request: %w", err)
	}
	var req fetch.WorkerRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return fmt.Errorf("decode request: %w", err)
	}
	resp := fetch.ExecuteWorker(context.Background(), req)
	out, err := json.Marshal(resp)
	if err != nil {
		return fmt.Errorf("encode response: %w", err)
	}
	_, err = os.Stdout.Write(out)
	return err
}
