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
	req := fetch.WorkerRequest{
		Source:        m.Source,
		Shape:         m.Shape,
		MaxBytes:      maxBytes,
		MaxConcurrent: m.MaxConcurrent,
		MaxPages:      m.MaxPages,
		Include:       m.Include,
		Exclude:       m.Exclude,
		Parsers:       m.Parsers,
		Driver:        m.Driver,
		Capture:       m.Capture,
		Tools:         m.Tools,
		Render:        m.Render,
		Reader:        m.Reader,
		ReaderOptions: m.ReaderOptions,
		KeepRaw:       m.KeepRaw,
	}
	if d, err := fetch.ValidateRenderWait(m.RenderWait); err == nil && d > 0 {
		req.RenderWaitMS = int(d.Milliseconds())
		if req.RenderWaitMS == 0 {
			req.RenderWaitMS = 1
		}
	}
	useRender := m.Render || strings.EqualFold(strings.TrimSpace(m.Driver), "chrome")
	allowCond := st.Versions > 0 && !useRender && m.Shape != "pages" &&
		m.Capture != fetch.CaptureScreenshot &&
		!fetch.HasTool(m.Tools, fetch.ToolScreenshot) &&
		!fetch.IsExternalDriver(m.Driver)
	if allowCond {
		req.ETag = st.ETag
		req.LastModified = st.LastModified
	}
	if m.HostInterval != "" {
		if d, err := time.ParseDuration(m.HostInterval); err == nil && d > 0 {
			req.HostIntervalMS = d.Milliseconds()
			if req.HostIntervalMS == 0 {
				req.HostIntervalMS = 1
			}
		}
	}
	return req
}

func workerDedupeKey(m store.Module) string {
	return workerDedupeKeyWithState(m, store.State{})
}

func workerDedupeKeyWithState(m store.Module, st store.State) string {
	hasVer := "0"
	etag, lm := "", ""
	useRender := m.Render || strings.EqualFold(strings.TrimSpace(m.Driver), "chrome")
	allowCond := st.Versions > 0 && !useRender && m.Shape != "pages" &&
		m.Capture != fetch.CaptureScreenshot &&
		!fetch.HasTool(m.Tools, fetch.ToolScreenshot) &&
		!fetch.IsExternalDriver(m.Driver)
	if allowCond {
		hasVer = "1"
		etag = st.ETag
		lm = st.LastModified
	}
	return strings.Join([]string{
		m.Source,
		m.Shape,
		fmt.Sprintf("render=%v", m.Render),
		"driver=" + m.Driver,
		"render_wait=" + m.RenderWait,
		"capture=" + m.Capture,
		"tools=" + strings.Join(canonicalLowerSet(m.Tools), "\x1f"),
		fmt.Sprintf("max_pages=%d", m.MaxPages),
		"inc=" + strings.Join(m.Include, "\x1f"),
		"exc=" + strings.Join(m.Exclude, "\x1f"),
		"parsers=" + strings.Join(canonicalLowerSet(m.Parsers), "\x1f"),
		"reader=" + m.Reader,
		fmt.Sprintf("keep_raw=%v", m.KeepRaw),
		"reader_opts=" + canonicalJSON(m.ReaderOptions),
		"headers_env=" + canonicalJSON(m.HeadersEnv),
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
