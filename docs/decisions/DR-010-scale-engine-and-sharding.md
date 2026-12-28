# DR-010: Single-host scale engine and coordinator-free multi-node sharding

**Date:** 2026-12-20. **Status:** decided. **Maintainer:** veronaimars.

## Question

How should open-source TIDED scale from tens of declared sources to 10,000+ HTTP, feed, sitemap,
and structured-document sources on a single local workstation or server (and linearly across
multiple hosts) without abandoning the single `CGO_ENABLED=0` static binary, process-level crash
isolation (`R-17`), or strict per-origin politeness?

## Context

The M0–M2 prototype implementation carried five structural bottlenecks that artificially capped
single-host throughput near ~50–200 sources:

1. **Serial polling loop:** `fetchDue` iterated modules one-by-one (`concurrency = 1`), letting a
   single slow or timing-out origin stall every other module (`R-04`).
2. **Cold process fork per URL:** spawning a fresh `tided fetch-worker` OS process for every module
   discarded HTTP/2 keep-alive pools, DNS caches, the 15-minute `robots.txt` TTL, and cross-module
   per-origin `Crawl-delay` pacing on every tick.
3. **Full-directory manifest walks:** `store.List` walked every module directory and opened every
   `manifest.json` on each tick, and `manifest.Apply` wrote manifests serially.
4. **Per-version blob duplication:** every version copied every blob into
   `versions/<ts>/blobs/<sha256>`, multiplying disk and inode usage by `keep_versions`.
5. **Per-URL `robots.txt` regex recompilation:** `internal/robots` re-parsed and recompiled rules
   on every URL check.

## Decision

Adopt a five-part scale engine inside the existing `CGO_ENABLED=0` Go binary:

1. **Warm NDJSON pooled `fetch-worker` with origin affinity (`internal/fetch/pool.go`):**
   - `tided fetch-worker -pool` runs inside the same stripped-environment, empty-workdir,
     process-group-isolated child process boundary (`R-17`), speaking newline-delimited JSON
     (`PoolRequest`/`PoolResponse` with correlation IDs) over `stdin`/`stdout`.
   - `fetch.WorkerPool` maintains `K` warm recycled worker processes (recycling after
     `DefaultPoolRecycleAfter` requests or immediately on error/crash) and routes requests by
     `FNV-1a(origin) % K`. Every module targeting the same origin hits the same warm worker,
     sharing one compiled 15-minute `robots.txt` cache (with per-origin singleflight), one
     per-origin `Crawl-delay` / `host_interval` pacemaker, and one HTTP/2 connection pool.
   - External drivers (`tided-driver-*`), Chrome renders, screenshots, and custom `TIDED_WORKER_BIN`
     hooks transparently fall back to single-shot isolated workers.
2. **Concurrent scheduler & singleflight deduplication (`cmd/tided/scheduler.go`):**
   - `tided sync`, `tided fetch`, and `tided daemon` accept `-concurrency N` (default `16`, max
     `512`, env `$TIDED_CONCURRENCY`) and `-quiet`.
   - `tided daemon` reuses one long-lived `fetch.WorkerPool` across ticks and shuts down cleanly on
     `SIGINT`/`SIGTERM`.
   - A singleflight deduplication map ensures sources shared by multiple projects still fetch once
     per pass (`M1`) under high concurrency.
3. **Sharded content-addressed blob pool, Merkle commitment, and GC (`internal/store/blobs.go`):**
   - Blobs live once at `<TIDED_HOME>/blobs/<sha[:2]>/<sha>` with atomic write-if-absent and
     transparent fallback reads from legacy per-version `blobs/` directories.
   - Each version records a deterministic pure-content `content_root_sha256` (`DR-009`).
   - `tided gc [-grace 5m]` reaps unreferenced shared blobs cleanly under `gc.lock`.
4. **Per-project fast catalog cache & batch apply (`internal/store/catalog.go`):**
   - `manifest.Apply` uses `store.AddBatch` (parallel write-if-changed + single `catalog.json`
     write), and `store.List` serves fresh `catalog.json` caches in a single read while keeping
     per-module `manifest.json` and `state.json` files inspectable on disk.
5. **Coordinator-free multi-node sharding (`-shard i/N`, `internal/store/shard.go`):**
   - `-shard i/N` (or `$TIDED_SHARD`) hashes each module by normalized origin (`scheme://host[:port]`)
     so `N` independent machines running the same `tided.toml` split work disjointly with zero
     central coordinator while preserving strict per-origin politeness on every node.

## Physical limits acknowledged honestly

- **Headless browser rendering (`render = true`):** Chromium consumes ~300–500 MB per instance;
  high-scale workloads should prefer feeds, sitemaps, structured readers, and plain-HTTP lenses and
  reserve rendering strictly for pages that require JavaScript execution.
- **Single-IP egress and managed WAFs:** high-volume polling against aggressive bot-management
  origins from one residential or office IP remains bounded by network politeness and origin policy;
  multi-egress routing belongs in external `tided-driver-*` plugins (`DR-003`).

## Verification

Reproducible single-host 1,000-URL and 10,000-URL benchmarks live in `hack/bench/scale.sh`.

Verified on `darwin/arm64` (`CGO_ENABLED=0`, local multi-origin loopback fixture, `shape = "page"`):

| Workload | Command | Cold sync (`200 OK`) | Warm revalidation (`304`) | `/robots.txt` per sweep | Parent max RSS | Sharded blobs |
|---|---|---:|---:|---:|---:|---:|
| 1,000 URLs (25 origins) | `sh hack/bench/scale.sh 1000 25 64` | 2.33 s (429.7 URLs/s) | 0.57 s (1,739.3 URLs/s) | 25 / 25 | 32.5 MiB | 525 (65 KiB) |
| 10,000 URLs (50 origins) | `sh hack/bench/scale.sh 10000 50 128` | 18.96 s (527.4 URLs/s) | 5.45 s (1,834.1 URLs/s) | 50 / 50 | 76.0 MiB | 5,025 (627 KiB) |

*Note: real internet sweeps add network RTT and origin `Crawl-delay`; the benchmark isolates keeper
scheduling, warm worker pooling, `robots.txt` singleflight caching, HTML5 shaping, and store I/O.*
