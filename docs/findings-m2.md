# Findings — M2.0 Spike (Fetcher Process Boundary and Render Tier)

**Date:** 2026-11-30. **Maintainer:** veronaimars. **Scope:** `docs/PHASES.md` M2.0 (`docs/DESIGN.md` §3, §5.2, §5.5).

## 1. Process boundary choice (R-17)

- **Self-reexec `tided fetch-worker` over stdin/stdout JSON** keeps TIDED a single static `CGO_ENABLED=0` Go binary across `darwin/arm64`, `linux/amd64`, and `windows/amd64` (verified by three-target cross-compilation in `hack/ci.sh`, 2026-11-30) while enforcing OS process isolation for standard HTTP shapes (`page`, `pages`, `raw`, `feed`, `json`, `links`). `shape = "news"` (`internal/news`) and `upkeep` (`internal/upkeep`) remain in-process and are tracked for follow-up isolation.
- Stripping `cmd.Env` removes `$TIDED_HOME` and `$HOME` from the child process while passing `TMPDIR`/`TEMP`/`TMP` pointed at an empty `os.MkdirTemp` working directory, so the worker cannot read the module store or sibling modules through default paths.
- Crash and flood containment: an uncaught panic, `SIGKILL`, or non-zero exit in `fetch-worker` returns an error without interrupting the supervisor or mutating stored versions; oversized stdout triggers immediate context cancellation + pipe close (avoiding stdout pipe deadlock) and `stderr` is capped at 4 KiB (verified by `TestM2WorkerProcessIsolationAndCrashContainment`, `TestFetchDueCrashContainmentPreservesStoreAndSiblingModules`, and `TestCompiledFetchWorkerSubcommandFailClosedNoBrowser`, 2026-11-30; host `sh hack/ci.sh` / `hack/acceptance/m2.sh` verified `M2: met` on macOS `darwin/arm64`, 2026-12-02).

## 2. Per-host politeness and `pages` link-walk (R-18, R-19)

- Serializing requests per origin with both a semaphore (`max_concurrent`, default `1`) and atomic slot reservation in `waitForOrigin` (`host_interval`, default `250ms`, updated by `robots.txt` `Crawl-delay` on refresh) prevents burst fetching during multi-page crawls (`shape = "pages"`) even when `max_concurrent > 1` (verified by `TestM2PagesCrawlRobotsRateLimitAndUserAgent` and `TestM2PerOriginConcurrencyLimit`, 2026-11-30).
- Politeness state (`last`, `rules`, `delays`) lives inside each `fetch-worker` invocation; sequential per-module execution in `fetchDue` prevents concurrent workers per pass, while cross-module shared pacing across distinct modules targeting the same origin remains a supervisor follow-up.
- `User-Agent: TIDED/0.1 (+https://tided.io/bot)` satisfies §5.5 while remaining matched by lowercase `"tided"` prefix rules in `internal/robots`.

## 3. Boilerplate stripping before hashing (R-21)

- Parsing HTML5 with `golang.org/x/net/html.Parse` (already a direct dependency in `go.mod`) and dropping `html.CommentNode` plus `<script>`, `<style>`, `<noscript>`, `<svg>`, `<head>`, `<nav>`, `<footer>`, `<aside>`, and `<template>` subtrees handles implicit HTML5 tag closure (such as omitted `</head>`) without regex backtracking or accidental body truncation, while preserving `<header>` so `<h1>` titles survive (verified by `TestM2BoilerplateStrippedChangeDetection`, 2026-11-30).

## 4. Render tier without CGO or extra Go dependencies (R-20, §5.2)

- Invoking an installed Chrome/Chromium binary directly inside `fetch-worker` with `--headless --disable-gpu --user-data-dir=<temp> --user-agent=... --dump-dom --virtual-time-budget=5000` avoids external DevTools/WebSocket dependencies (`chromedp` deferred), preserves `CGO_ENABLED=0` cross-builds on all three DR-002 targets, and fails closed with `errored: no browser` when absent (verified by `TestM2RenderTierNoBrowserFailsClosedAndFixtureRenders`, 2026-11-30).
- Changed 2026-12-30: TIDED steers the same browser itself, over a pipe and still without a dependency, because `--dump-dom` sets no limit on what a page asks for (`docs/design/m2-fetch-isolation.md` §4). The trade-off below stands: the HTTP status could be read that way, and is not yet.
- Known trade-off of `--dump-dom` vs full CDP: `robots.txt` is checked for the initial URL before Chrome launches, and HTTP 4xx/5xx error pages rendered by Chrome cannot be distinguished from 200 status codes without switching to CDP in a later slice.
