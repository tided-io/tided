package fetch

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tided-io/tided/internal/netguard"
	"github.com/tided-io/tided/internal/reader"
)

const (
	// DefaultPoolSlots bounds the number of warm recycled fetch-worker OS processes kept alive.
	DefaultPoolSlots = 8
	// DefaultPoolSlotConcurrency bounds concurrent in-flight requests per warm worker process.
	DefaultPoolSlotConcurrency = 16
	// DefaultPoolRecycleAfter recycles a warm worker cleanly once it has completed this many jobs.
	DefaultPoolRecycleAfter = 2000
	// maxPoolLineBytes bounds one NDJSON response line read from a warm worker (48 MiB).
	maxPoolLineBytes = 48 << 20
)

// PoolRequest wraps one WorkerRequest with a correlation ID for NDJSON pooled worker stdio.
type PoolRequest struct {
	ID  uint64        `json:"id"`
	Req WorkerRequest `json:"req"`
}

// PoolResponse wraps one WorkerResponse with its matching request correlation ID.
type PoolResponse struct {
	ID   uint64         `json:"id"`
	Resp WorkerResponse `json:"resp"`
}

// ServeWorkerPool runs inside the isolated `tided fetch-worker -pool` child process.
// It shares one polite HTTP/2 Client (compiled 15m robots.txt cache + per-origin pacing) across
// up to concurrency simultaneous in-flight requests, speaking NDJSON over stdin/stdout (DR-010).
func ServeWorkerPool(ctx context.Context, stdin io.Reader, stdout io.Writer, concurrency int) error {
	if concurrency <= 0 {
		concurrency = DefaultPoolSlotConcurrency
	}
	if concurrency > 128 {
		concurrency = 128
	}
	client, clientErr := NewWorkerClient()
	sem := make(chan struct{}, concurrency)
	var writeMu sync.Mutex
	var wg sync.WaitGroup

	br := bufio.NewReaderSize(stdin, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := strings.TrimSpace(string(line))
			if trimmed != "" {
				var pr PoolRequest
				if jerr := json.Unmarshal([]byte(trimmed), &pr); jerr != nil {
					writeMu.Lock()
					_ = json.NewEncoder(stdout).Encode(PoolResponse{
						ID:   pr.ID,
						Resp: WorkerResponse{Error: "malformed pool request: " + jerr.Error()},
					})
					writeMu.Unlock()
				} else {
					sem <- struct{}{}
					wg.Add(1)
					go func(req PoolRequest) {
						defer wg.Done()
						defer func() { <-sem }()
						rctx, cancel := context.WithTimeout(ctx, workerTimeoutFor(req.Req))
						defer cancel()
						var resp WorkerResponse
						if clientErr != nil {
							// An invalid opt-out value: every request fails before anything is fetched.
							resp = failResponse(clientErr)
						} else {
							resp = ExecuteWorkerWithClient(rctx, client, req.Req)
						}
						out, merr := json.Marshal(PoolResponse{ID: req.ID, Resp: resp})
						if merr != nil {
							out, _ = json.Marshal(PoolResponse{
								ID:   req.ID,
								Resp: WorkerResponse{Error: "encode pool response: " + merr.Error()},
							})
						}
						out = append(out, '\n')
						writeMu.Lock()
						_, _ = stdout.Write(out)
						writeMu.Unlock()
					}(pr)
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			wg.Wait()
			return err
		}
	}
	wg.Wait()
	return nil
}

func workerTimeoutFor(req WorkerRequest) time.Duration {
	timeout := 90 * time.Second
	if req.Shape == "pages" {
		timeout = 3 * time.Minute
	}
	if req.RenderWaitMS > 0 {
		extra := time.Duration(req.RenderWaitMS) * time.Millisecond
		if extra > MaxRenderWait {
			extra = MaxRenderWait
		}
		timeout += extra
	}
	return timeout
}

// WorkerPool manages K warm, crash-isolated `tided fetch-worker -pool` OS processes with
// deterministic origin-affinity routing so every request to the same origin shares one compiled
// 15m robots.txt cache, one per-origin Crawl-delay pacemaker, and one HTTP/2 connection pool.
type WorkerPool struct {
	workerBin          string
	perSlotConcurrency int
	recycleAfter       int
	slots              []*workerSlot
	nextID             atomic.Uint64
	closed             atomic.Bool
}

type workerSlot struct {
	pool *WorkerPool
	mu   sync.Mutex
	proc *poolProc
}

type poolProc struct {
	cmd     *exec.Cmd
	cancel  context.CancelFunc
	tmpDir  string
	stdin   io.WriteCloser
	writeMu sync.Mutex
	stderr  *limitedBuffer

	pendMu  sync.Mutex
	pending map[uint64]chan poolResult
	dead    bool
	deadErr error
	served  int
	done    chan struct{}
}

type poolResult struct {
	resp WorkerResponse
	err  error
}

// NewWorkerPool constructs a lazy warm worker pool. Call Close() when done to reap children.
func NewWorkerPool(workerBin string, slots, perSlotConcurrency int) *WorkerPool {
	if slots <= 0 {
		slots = DefaultPoolSlots
	}
	if slots > 32 {
		slots = 32
	}
	if perSlotConcurrency <= 0 {
		perSlotConcurrency = DefaultPoolSlotConcurrency
	}
	if perSlotConcurrency > 128 {
		perSlotConcurrency = 128
	}
	p := &WorkerPool{
		workerBin:          workerBin,
		perSlotConcurrency: perSlotConcurrency,
		recycleAfter:       DefaultPoolRecycleAfter,
		slots:              make([]*workerSlot, slots),
	}
	for i := range p.slots {
		p.slots[i] = &workerSlot{pool: p}
	}
	return p
}

// Close shuts down all warm worker subprocesses cleanly and removes their temporary working dirs.
func (p *WorkerPool) Close() {
	if p == nil {
		return
	}
	p.closed.Store(true)
	for _, s := range p.slots {
		s.mu.Lock()
		proc := s.proc
		s.proc = nil
		s.mu.Unlock()
		if proc != nil {
			proc.shutdown()
		}
	}
}

func canUseWarmPool(workerBin string, req WorkerRequest) bool {
	if IsExternalDriver(req.Driver) {
		return false
	}
	if workerBin == "" && strings.TrimSpace(os.Getenv("TIDED_WORKER_BIN")) != "" {
		return false
	}
	if req.Render || strings.EqualFold(strings.TrimSpace(req.Driver), "chrome") {
		return false
	}
	if req.Shape == "pages" || req.Capture == CaptureScreenshot || HasTool(req.Tools, ToolScreenshot) {
		return false
	}
	return true
}

func originHashSlot(rawURL string, n int) int {
	if n <= 1 {
		return 0
	}
	key := strings.TrimSpace(rawURL)
	if u, err := url.Parse(key); err == nil && u.Scheme != "" && u.Host != "" {
		key = strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum64() % uint64(n))
}

// Do executes req through the origin-affine warm worker slot (or transparently delegates to
// single-shot RunWorker for external drivers, Chrome renders, or custom TIDED_WORKER_BIN hooks).
func (p *WorkerPool) Do(ctx context.Context, req WorkerRequest) (WorkerResponse, error) {
	if _, err := RobotsOptOutFromEnv(); err != nil {
		return WorkerResponse{}, err
	}
	if p == nil || p.closed.Load() || !canUseWarmPool(p.workerBin, req) {
		return runWorkerGated(ctx, p.binOrEmpty(), req, p.precheck())
	}
	if err := reader.ValidateSlug(req.Reader); err != nil {
		return WorkerResponse{}, err
	}
	if reader.IsExternal(req.Reader) && strings.TrimSpace(req.ReaderBin) == "" {
		rbin, err := reader.ResolveExternal(req.Reader)
		if err != nil {
			return WorkerResponse{}, err
		}
		req.ReaderBin = rbin
	}

	slot := p.slots[originHashSlot(req.Source, len(p.slots))]
	proc, err := slot.getOrStart()
	if err != nil {
		return WorkerResponse{}, err
	}

	id := p.nextID.Add(1)
	ch := make(chan poolResult, 1)

	proc.pendMu.Lock()
	if proc.dead {
		derr := proc.deadErr
		proc.pendMu.Unlock()
		slot.evict(proc)
		// Retry once on a freshly spawned worker if the prior one was recycled/dead before send.
		proc, err = slot.getOrStart()
		if err != nil {
			return WorkerResponse{}, err
		}
		proc.pendMu.Lock()
		if proc.dead {
			derr = proc.deadErr
			proc.pendMu.Unlock()
			return WorkerResponse{}, derr
		}
	}
	proc.pending[id] = ch
	proc.served++
	shouldRecycle := proc.served >= p.recycleAfter
	proc.pendMu.Unlock()

	line, err := json.Marshal(PoolRequest{ID: id, Req: req})
	if err != nil {
		proc.dropPending(id)
		return WorkerResponse{}, fmt.Errorf("encode pool request: %w", err)
	}
	line = append(line, '\n')

	proc.writeMu.Lock()
	_, werr := proc.stdin.Write(line)
	proc.writeMu.Unlock()
	if werr != nil {
		proc.dropPending(id)
		slot.evict(proc)
		proc.kill()
		return WorkerResponse{}, fmt.Errorf("write pooled worker request: %w", werr)
	}

	rctx, cancel := context.WithTimeout(ctx, workerTimeoutFor(req)+5*time.Second)
	defer cancel()

	var res poolResult
	select {
	case res = <-ch:
	case <-rctx.Done():
		proc.dropPending(id)
		return WorkerResponse{}, rctx.Err()
	}

	if shouldRecycle {
		slot.evictIfIdle(proc)
	}

	if res.err != nil {
		return WorkerResponse{}, res.err
	}
	res.resp = normalizeResponse(res.resp)
	if res.resp.Error != "" {
		return res.resp, ErrorFromResponse(res.resp)
	}
	if res.resp.NotModified && strings.TrimSpace(req.ETag) == "" && strings.TrimSpace(req.LastModified) == "" {
		return WorkerResponse{}, errors.New("fetcher process returned not_modified without conditional validator")
	}
	return res.resp, nil
}

// precheck returns the robots precheck runner for requests this pool hands to an external driver.
// A live pool answers prechecks on its own warm workers, so they share the pool's compiled
// robots.txt cache with every other fetch to that origin; otherwise a single-shot child answers.
func (p *WorkerPool) precheck() Precheck {
	// Only a pool whose children are the keeper's own executable answers prechecks. A pool handed
	// another binary leaves them to a single-shot child of the keeper itself.
	if p == nil || p.closed.Load() || p.workerBin != "" || !canUseWarmPool(p.workerBin, WorkerRequest{Precheck: true}) {
		return runBuiltinPrecheck
	}
	return func(ctx context.Context, req WorkerRequest) (WorkerResponse, error) {
		return p.Do(ctx, WorkerRequest{Source: req.Source, PrecheckSources: req.PrecheckSources, Precheck: true})
	}
}

func (p *WorkerPool) binOrEmpty() string {
	if p == nil {
		return ""
	}
	return p.workerBin
}

func (p *WorkerPool) resolveBinary() (string, error) {
	bin := p.workerBin
	if bin == "" {
		self, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("resolve worker binary: %w", err)
		}
		bin = self
	}
	if found, err := exec.LookPath(bin); err == nil {
		bin = found
	}
	if !filepath.IsAbs(bin) {
		if abs, err := filepath.Abs(bin); err == nil {
			bin = abs
		}
	}
	return bin, nil
}

func (s *workerSlot) getOrStart() (*poolProc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pool.closed.Load() {
		return nil, errors.New("worker pool closed")
	}
	if s.proc != nil {
		s.proc.pendMu.Lock()
		dead := s.proc.dead
		s.proc.pendMu.Unlock()
		if !dead {
			return s.proc, nil
		}
		s.proc = nil
	}
	proc, err := s.pool.spawnProc()
	if err != nil {
		return nil, err
	}
	s.proc = proc
	return proc, nil
}

func (s *workerSlot) evict(target *poolProc) {
	s.mu.Lock()
	if s.proc == target {
		s.proc = nil
	}
	s.mu.Unlock()
}

func (s *workerSlot) evictIfIdle(target *poolProc) {
	s.mu.Lock()
	if s.proc != target {
		s.mu.Unlock()
		return
	}
	target.pendMu.Lock()
	idle := len(target.pending) == 0
	target.pendMu.Unlock()
	if idle {
		s.proc = nil
		s.mu.Unlock()
		go target.shutdown()
		return
	}
	s.mu.Unlock()
}

func (p *WorkerPool) spawnProc() (*poolProc, error) {
	bin, err := p.resolveBinary()
	if err != nil {
		return nil, err
	}
	tmpDir, err := os.MkdirTemp("", "tided-pool-worker-*")
	if err != nil {
		return nil, fmt.Errorf("pool worker temp dir: %w", err)
	}
	pctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(pctx, bin, "fetch-worker", "-pool", "-concurrency", fmt.Sprintf("%d", p.perSlotConcurrency))
	cmd.Dir = tmpDir
	cmd.Env = sanitizedWorkerEnv(tmpDir)
	netguard.ConfigureSubprocess(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("pool worker stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		_ = stdin.Close()
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("pool worker stdout pipe: %w", err)
	}
	stderr := &limitedBuffer{max: 4 << 10}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		cancel()
		_ = stdin.Close()
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("start pooled worker: %w", err)
	}

	proc := &poolProc{
		cmd:     cmd,
		cancel:  cancel,
		tmpDir:  tmpDir,
		stdin:   stdin,
		stderr:  stderr,
		pending: map[uint64]chan poolResult{},
		done:    make(chan struct{}),
	}
	go proc.readLoop(stdout)
	return proc, nil
}

func (proc *poolProc) readLoop(stdout io.ReadCloser) {
	defer close(proc.done)
	defer os.RemoveAll(proc.tmpDir)
	br := bufio.NewReaderSize(stdout, 64<<10)
	var loopErr error
	for {
		line, err := readBoundedLine(br, maxPoolLineBytes)
		if len(line) > 0 {
			var pr PoolResponse
			if jerr := json.Unmarshal(line, &pr); jerr != nil {
				loopErr = fmt.Errorf("pooled worker malformed JSON: %w", jerr)
				break
			}
			proc.deliver(pr.ID, poolResult{resp: pr.Resp})
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				loopErr = err
			}
			break
		}
	}
	_ = proc.stdin.Close()
	waitErr := proc.cmd.Wait()
	if loopErr == nil && waitErr != nil {
		msg := strings.TrimSpace(proc.stderr.String())
		if len(msg) > 240 {
			msg = msg[:240]
		}
		if msg != "" {
			loopErr = fmt.Errorf("pooled worker exited (%v): %s", waitErr, msg)
		} else {
			loopErr = fmt.Errorf("pooled worker exited: %w", waitErr)
		}
	}
	if loopErr == nil {
		loopErr = errors.New("pooled worker closed unexpectedly")
	}
	proc.failAll(loopErr)
}

func readBoundedLine(br *bufio.Reader, limit int) ([]byte, error) {
	var buf []byte
	for {
		frag, isPrefix, err := br.ReadLine()
		if len(frag) > 0 {
			if len(buf)+len(frag) > limit {
				return nil, errors.New("pooled worker exceeded line ceiling")
			}
			buf = append(buf, frag...)
		}
		if err != nil {
			return buf, err
		}
		if !isPrefix {
			return buf, nil
		}
	}
}

func (proc *poolProc) deliver(id uint64, res poolResult) {
	proc.pendMu.Lock()
	ch, ok := proc.pending[id]
	if ok {
		delete(proc.pending, id)
	}
	proc.pendMu.Unlock()
	if ok {
		ch <- res
	}
}

func (proc *poolProc) dropPending(id uint64) {
	proc.pendMu.Lock()
	delete(proc.pending, id)
	proc.pendMu.Unlock()
}

func (proc *poolProc) failAll(err error) {
	proc.pendMu.Lock()
	proc.dead = true
	proc.deadErr = err
	rem := proc.pending
	proc.pending = map[uint64]chan poolResult{}
	proc.pendMu.Unlock()
	for _, ch := range rem {
		ch <- poolResult{err: err}
	}
}

func (proc *poolProc) shutdown() {
	proc.writeMu.Lock()
	_ = proc.stdin.Close()
	proc.writeMu.Unlock()
	select {
	case <-proc.done:
	case <-time.After(3 * time.Second):
		proc.kill()
		<-proc.done
	}
}

func (proc *poolProc) kill() {
	proc.cancel()
	proc.writeMu.Lock()
	_ = proc.stdin.Close()
	proc.writeMu.Unlock()
}
