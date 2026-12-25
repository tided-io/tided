package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tided-io/tided/internal/envelope"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/store"
)

const (
	defaultConcurrency = 16
	maxConcurrency     = 512
)

// FetchOptions controls concurrent, sharded, warm-pooled keeper sweeps (DR-010).
type FetchOptions struct {
	Project       string
	Force         bool
	Concurrency   int
	Shard         store.Shard
	Pool          *fetch.WorkerPool // optional long-lived warm pool (reused across daemon ticks)
	DueLeadTime   time.Duration     // optional daemon lookahead so fixed-tick polls refresh before expiry
	IgnoreBackoff bool              // explicit operator sync bypasses non-news retry backoff
	Quiet         bool
}

func envConcurrency() int {
	if raw := strings.TrimSpace(os.Getenv("TIDED_CONCURRENCY")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 1 {
			if n > maxConcurrency {
				return maxConcurrency
			}
			return n
		}
	}
	return defaultConcurrency
}

func envShard() string {
	return strings.TrimSpace(os.Getenv("TIDED_SHARD"))
}

func normalizeConcurrency(n int) int {
	if n <= 0 {
		n = envConcurrency()
	}
	if n < 1 {
		return 1
	}
	if n > maxConcurrency {
		return maxConcurrency
	}
	return n
}

func poolShapeFor(concurrency int) (slots int, perSlot int) {
	c := normalizeConcurrency(concurrency)
	slots = fetch.DefaultPoolSlots
	if c < slots {
		slots = c
	}
	if c >= 64 {
		slots = 16
	}
	if slots < 1 {
		slots = 1
	}
	perSlot = (c + slots - 1) / slots
	if perSlot < 4 {
		perSlot = 4
	}
	if perSlot > 64 {
		perSlot = 64
	}
	return slots, perSlot
}

var defaultRunFetchWorkerPtr = reflect.ValueOf(runFetchWorker).Pointer()

func isDefaultFetchWorker() bool {
	return reflect.ValueOf(runFetchWorker).Pointer() == defaultRunFetchWorkerPtr
}

// fetchDue fetches every due module of the project concurrently using the default concurrency
// and optional $TIDED_SHARD filter. Shared sources are deduplicated per pass (M1).
func fetchDue(project string, force bool) error {
	sh, err := store.ParseShard(envShard())
	if err != nil {
		return err
	}
	return fetchDueWithOptions(FetchOptions{
		Project:     project,
		Force:       force,
		Concurrency: envConcurrency(),
		Shard:       sh,
	})
}

type dedupeFlight struct {
	done chan struct{}
	resp fetch.WorkerResponse
	err  error
}

type dueItem struct {
	mod store.Module
	st  store.State
}

func fetchDueWithOptions(opts FetchOptions) error {
	conc := normalizeConcurrency(opts.Concurrency)
	mods, _ := store.List(opts.Project)
	mods = opts.Shard.Filter(mods)
	if len(mods) == 0 {
		return nil
	}

	// Read states in parallel so checking 10,000 modules on NVMe completes in milliseconds.
	states := make([]store.State, len(mods))
	{
		stWorkers := min(32, len(mods))
		ch := make(chan int, len(mods))
		for i := range mods {
			ch <- i
		}
		close(ch)
		var wg sync.WaitGroup
		for w := 0; w < stWorkers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range ch {
					states[idx] = store.GetState(mods[idx].Project, mods[idx].Name)
				}
			}()
		}
		wg.Wait()
	}

	now := time.Now().UTC()
	var due []dueItem
	var failures []error
	keyLimits := map[string]int{}
	budgetCache := map[string]int{}
	projectLimit := func(proj string) int {
		if v, ok := budgetCache[proj]; ok {
			return v
		}
		v := envelope.Ceilings(proj).BytesPerFetch
		budgetCache[proj] = v
		return v
	}

	for i, m := range mods {
		st := states[i]
		if m.Shape == "news" && st.NextAttempt.After(now) {
			failures = append(failures, fmt.Errorf("%s/%s: retry deferred until %s", m.Project, m.Name, st.NextAttempt.Format(time.RFC3339)))
			continue
		}
		stForDue := st
		if opts.IgnoreBackoff {
			stForDue.NextAttempt = time.Time{}
		}
		if !opts.Force && !store.IsDueWithLead(m, stForDue, now, opts.DueLeadTime) {
			continue
		}
		due = append(due, dueItem{mod: m, st: st})
		if m.Shape != "folder" && m.Shape != "news" {
			k := workerDedupeKeyWithState(m, st)
			if lim := projectLimit(m.Project); lim > keyLimits[k] {
				keyLimits[k] = lim
			}
		}
	}
	if len(due) == 0 {
		return errors.Join(failures...)
	}

	// Use caller-supplied long-lived pool, or spin up an ephemeral warm pool for multi-module sweeps.
	pool := opts.Pool
	var ownPool *fetch.WorkerPool
	usePool := isDefaultFetchWorker() && strings.TrimSpace(os.Getenv("TIDED_WORKER_BIN")) == ""
	if pool == nil && usePool && len(due) >= 2 {
		slots, perSlot := poolShapeFor(min(conc, len(due)))
		ownPool = fetch.NewWorkerPool("", slots, perSlot)
		pool = ownPool
		defer ownPool.Close()
	}

	execFetch := func(ctx context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		if pool != nil && usePool {
			return pool.Do(ctx, req)
		}
		return runFetchWorker(ctx, req)
	}

	// Singleflight deduplication map guarantees a source shared by multiple projects/modules
	// is fetched exactly once per pass even under high concurrency.
	var flightMu sync.Mutex
	flights := map[string]*dedupeFlight{}

	runDeduped := func(ctx context.Context, key string, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
		flightMu.Lock()
		if f, ok := flights[key]; ok {
			flightMu.Unlock()
			<-f.done
			return f.resp, f.err
		}
		f := &dedupeFlight{done: make(chan struct{})}
		flights[key] = f
		flightMu.Unlock()

		f.resp, f.err = execFetch(ctx, req)
		close(f.done)
		return f.resp, f.err
	}

	var (
		failMu      sync.Mutex
		logMu       sync.Mutex
		changedCnt  atomic.Int64
		sameCnt     atomic.Int64
		errCnt      atomic.Int64
		workerCount = min(conc, len(due))
	)
	workCh := make(chan dueItem, len(due))
	for _, it := range due {
		workCh <- it
	}
	close(workCh)

	var wg sync.WaitGroup
	for w := 0; w < workerCount; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range workCh {
				m, st := it.mod, it.st
				var changed bool
				var err error
				if m.Shape == "folder" || m.Shape == "news" {
					changed, err = fetchOne(m)
				} else {
					k := workerDedupeKeyWithState(m, st)
					modLimit := projectLimit(m.Project)
					reqLimit := keyLimits[k]
					if reqLimit <= 0 {
						reqLimit = modLimit
					}
					resp, recipe, ferr := runFetchWithRecipeEscalation(
						context.Background(),
						m,
						st,
						reqLimit,
						func(ctx context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
							return runDeduped(ctx, k, req)
						},
						execFetch,
					)
					err = ferr
					if err == nil && !resp.NotModified && modLimit > 0 {
						if resp.RawBytes > modLimit {
							err = fmt.Errorf("%s: body exceeds bytes_per_fetch limit (%d bytes)", m.Source, modLimit)
						} else {
							for _, f := range resp.Files {
								if len(f.Content) > modLimit {
									err = fmt.Errorf("%s: body exceeds bytes_per_fetch limit (%d bytes)", m.Source, modLimit)
									break
								}
							}
						}
					}
					if err != nil {
						store.RecordAttempt(m.Project, m.Name, err)
						maybeRecordRelocationHint(m, err)
					} else if resp.NotModified {
						if touchErr := store.TouchNotModifiedWithPolicy(m.Project, m.Name, resp.ETag, resp.LastModified, resp.RobotsPolicy); touchErr != nil {
							err = touchErr
							store.RecordAttempt(m.Project, m.Name, err)
						}
					} else {
						var srcAsOf time.Time
						if resp.SourceAsOf != "" {
							if parsed, perr := time.Parse(time.RFC3339, resp.SourceAsOf); perr == nil {
								srcAsOf = parsed.UTC()
							}
						}
						changed, err = store.PutFilesWithMeta(m.Project, m.Name, resp.ToStoreFiles(), store.PutMeta{
							ETag:            resp.ETag,
							LastModified:    resp.LastModified,
							SourceAsOf:      srcAsOf,
							SourceAsOfBasis: resp.SourceAsOfBasis,
							Recipe:          recipe,
							RobotsPolicy:    resp.RobotsPolicy,
						})
					}
				}
				switch {
				case err != nil:
					errCnt.Add(1)
					failMu.Lock()
					failures = append(failures, fmt.Errorf("%s/%s: %w", m.Project, m.Name, err))
					failMu.Unlock()
					if !opts.Quiet {
						logMu.Lock()
						fmt.Fprintf(os.Stderr, "%s/%s: error: %v\n", m.Project, m.Name, err)
						logMu.Unlock()
					}
				case changed:
					changedCnt.Add(1)
					if !opts.Quiet {
						logMu.Lock()
						fmt.Fprintf(os.Stderr, "%s/%s: fetched, changed\n", m.Project, m.Name)
						logMu.Unlock()
					}
				default:
					sameCnt.Add(1)
					if !opts.Quiet {
						logMu.Lock()
						fmt.Fprintf(os.Stderr, "%s/%s: fetched, same\n", m.Project, m.Name)
						logMu.Unlock()
					}
				}
			}
		}()
	}
	wg.Wait()

	if opts.Quiet {
		fmt.Fprintf(os.Stderr, "sweep complete: %d due (%d changed, %d same, %d errors)\n",
			len(due), changedCnt.Load(), sameCnt.Load(), errCnt.Load())
	}
	return errors.Join(failures...)
}
