# Limitations

TIDED is in pre-0.1 private development. This page lists every known behavioral boundary and
unfinished phase item so readers can judge what works today versus what remains planned.
[docs/PHASES.md](../PHASES.md) is authoritative for milestone state.

## Pre-launch and packaging

- **No public release tag or binary distribution yet.** Build from source with Go 1.27+
  (`CGO_ENABLED=0 go build -o ./tided ./cmd/tided`). Signed/notarized macOS binaries, the
  Homebrew tap cask (`tided-io/tided`), `install.sh`, and per-user `launchd` service registration
  belong to M3 (manual fresh-VM lab gate currently `pending lab`).
- **Private repository, no `LICENSE` yet.** Apache-2.0 (`LICENSE` and `NOTICE`) lands at public
  launch (M6) under [DR-003](../decisions/DR-003-open-source-scope-and-contracts.md).
- **Platform tiers (DR-002):** macOS (`darwin/arm64`) and Linux (`linux/amd64`) are tier 1 for the
  CLI, daemon, and MCP server; Windows (`windows/amd64`) is tier 2 (compiled in `sh hack/ci.sh`,
  best-effort HTTP fetching).

## Fetch isolation and acquisition boundaries

- **`shape = "news"` and `tided upkeep` currently run in-process.** Standard HTTP and rendered
  shapes (`page`, `pages`, `raw`, `feed`, `json`, `links`) execute inside the isolated
  `tided fetch-worker` child process with a stripped environment and bounded pipes. Moving `news`
  and `upkeep` behind `fetch-worker` (and updating their `User-Agent` from
  `tided/0.1 (+https://tided.io)` to `TIDED/0.1 (+https://tided.io/bot)`) is a tracked M2
  follow-up.
- **Cross-module per-origin pacing is per worker pass.** Politeness state (`host_interval`,
  `max_concurrent`, `robots.txt` `Crawl-delay`, with `Crawl-delay > 60s` failing closed) is
  enforced within each `fetch-worker` invocation; sequential per-module scheduling in `fetchDue`
  prevents overlapping workers in one tick, while cross-module origin coordination across ticks
  remains a supervisor follow-up.
- **Headless render tier (`render = true`) uses `--dump-dom`.** It invokes an installed local
  Chrome or Chromium binary and fails closed with `errored: no browser` when absent. Known
  `--dump-dom` limits: `robots.txt` is checked on the initial URL before browser launch, and HTTP
  4xx/5xx error pages rendered by Chrome cannot be distinguished from HTTP 200 without moving to
  CDP in a later slice ([docs/findings-m2.md](../findings-m2.md)).
- **Unimplemented M2 follow-ups:**
  - `R-38` environment-variable credential injection (header/query credentials resolved at fetch
    time without writing secrets to manifests, stores, logs, or envelopes) is not yet implemented.
  - Corporate-root TLS verification against a custom CA fixture has not yet been automated.
- **Unimplemented manifest features:**
  - `shape = "repo"` (git repository shape named in R-06) is not yet implemented.
  - `driver = "..."` per-module external driver selection in `tided.toml` is planned for M2
    follow-up / M5 (currently overridden via `$TIDED_WORKER_BIN` for testing).

## Read path and MCP boundaries

- **MCP `resources.subscribe` / `notifications/resources/updated` (R-13)** is not yet wired.
- **`tokens_estimate` is an estimate**, never a tokenizer count ([docs/DESIGN.md](../DESIGN.md) §6.4; currently uncalibrated `bytes/4`).
- **Generic `keep_versions` pruning is not yet implemented** in `internal/store` (only `shape = "news"` prunes snapshots to its bounded retention ceiling).
- **Binary artifacts are intentionally withheld from text reads:** PDFs, archives, images, and
  invalid UTF-8 (excluding `image/svg+xml`) return `"binary": true`, `"content": ""`, and
  `"tokens_estimate": 0` with exact `sha256`, `bytes`, `source`, and `content_type`.

## Local daemon and upkeep

- **Single-machine store only.** `tided upkeep` validates configured paths on the local machine
  and does not provide cross-device sync or automatic path-rename tracking
  ([docs/design/reference-upkeep.md](../design/reference-upkeep.md)).
- **Concurrent processes share the store through advisory locks on a local filesystem.** The
  daemon, any number of `tided mcp` servers, and the CLI may run at once: module `state.json`
  and the daily budget counters are updated under an exclusive `flock(2)` lock (`state.lock` per
  module, `counter.lock` per harness) and replaced atomically (temp file, `fsync`, rename), so
  concurrent updates are not lost and a crash mid-write leaves the previous file intact. On
  Windows (tier 2) the lock serialises goroutines within one process only; writes stay atomic,
  but updates from separate processes can still be lost. The budget check before a read and the
  charge after it are separate steps, so concurrent reads can overshoot `tokens_per_day` by the
  reads in flight.
- **Local CLI, daemon, MCP server, and open `fetch-worker` drivers only.** External UI clients,
  cross-device sync, and custom drivers live outside this repository and attach strictly over the
  documented wire contracts ([DR-003](../decisions/DR-003-open-source-scope-and-contracts.md)).
