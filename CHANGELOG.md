# Changelog

All notable changes to TIDED are documented in this file.
This repository follows Conventional Commits and authoritative milestone tracking in `docs/PHASES.md`.

## [Unreleased]

### Changed
- **Keeper-side driver gate (`M2.9`, `DR-011`, R-59):** the keeper now checks `robots.txt` in a built-in worker child and paces dispatches per origin before it starts any external `tided-driver-<slug>` fetch or discovery driver. A module with `driver = "<slug>"` whose source `robots.txt` disallows now fails with `disallowed by robots.txt`, as built-in fetches always have.

### Added
- **Operator `robots.txt` opt-out (R-60):** the environment variable `TIDED_ROBOTS_OPT_OUT` (exact host, `*.domain`, or `*`) is the one off switch for `robots.txt`. Content fetched under it carries `robots_policy = "operator_opt_out"` in `tided status`, the read envelope and the discovery report. No manifest key, flag, MCP argument or request field sets it.

## [0.1.0-rc.1] — 2026-12-21

First public pre-release candidate of the Apache-2.0 TIDED open-source core (`M0`–`M2.8` done; `M3` packaging & source-build Homebrew tap live while signed macOS Developer ID cask notarization awaits lab completion).

### Added
- **Walking Skeleton, Manifests & Budgets (`M0`–`M1`):** `tided add`, `tided sync`, `tided fetch`, `tided daemon`, `tided status [-json]`, `tided read`, `tided grep`, `tided mcp` (stdio), per-project `tided.toml` manifests, shared-source deduplication, and hard per-read / per-day byte and token budgets.
- **Fetch Isolation, Politeness & Scale Engine (`M2`, `DR-010`):** Isolated stripped-env worker subprocesses across all network shapes (`fetch-worker`, `news-worker`, `upkeep-worker`, `discover-worker`), dial-time SSRF & DNS-rebinding protection (`internal/netguard`), corporate-root TLS CA loading (`SSL_CERT_FILE` / `SSL_CERT_DIR`), `R-38` env-var auth headers (`headers_env` / `-header-env`), canonical `TIDED/0.1 (+https://tided.io/bot)` User-Agent, compiled `robots.txt` cache, hop-0 `304 Not Modified`, shared content-addressed blob pool (`tided gc`), origin-affinity `-shard i/N`, and warm `fetch-worker -pool` sweeps (10,000 URLs verified at 5.14 s warm 304 on Apple silicon).
- **Adaptive Fetch Recipes & Escalation Memory:** Opt-in `fallback_drivers`, `fallback_render_wait`, `wait_selector`, and `min_content_bytes` with persisted `State.Recipe` success criteria so subsequent sweeps reuse proven drivers/JS waits directly, plus `tided recipe show|set|reset` and Graphula feature export.
- **Structural Extraction, Pluggable Drivers & One-Shot Snapshots (`M2.5`–`M2.6`):** `internal/pagecomp` HTML5 byte-span extraction (`shape = "components"`, `tided parse`), capture packages, external `tided-driver-<slug>` contract, and ad-hoc `tided fetch <url>` with `-screenshot-out`, `-full-page`, `-viewport`, and `-wait-selector`.
- **Polite Discovery, Sitemaps & BYOK Seed Search (`M2.8`):** `tided discover` (`-mode probe|surface|relocate|dig`), gzipped & Google News/CMS sitemaps, `tided.search/v1` BYOK seed search (`brave`, `google`, `searxng`, `tided-search-<slug>`), and portable `skills/tided-discover/SKILL.md`.
- **Freshness Engine, Corridor Watchers & Optional Graphula Gates (`M2.7`, `DR-007`):** 63-bit packed active-window bitmask (`[module.freshness]`), DST-exact clocks, `internal/corridor` local change watchers (`tided corridor check`, `tided invalidate`), read-only `404`/`410` auto-relocation hints, `tided features`, and optional fail-closed `tided gate` (`graphula/v1`).
- **3-Layer Untrusted-Content MCP Security, Readers, History & Push (`DR-008`, `DR-009`, `R-13`, `R-58`):** Collision-safe nonce framing (`framing = "delimited"`), constrained `exposure = "structured"`, compile-time read-only `internal/mcpserver`, file-agnostic Go `Reader` interface (`csv`, `json-select`, external `tided-reader-<slug>`), `tided versions` / `tided diff` / `tided removals` / point-in-time `version` & `as_of` reads (CLI + MCP), and live MCP `resources.subscribe` (`notifications/resources/updated`).
- **Install & Packaging (`M3` software deliverables):** Per-user `tided install` / `tided uninstall [--purge]` (macOS `launchd` & Linux `systemd --user`), checksum-verified `install.sh`, `hack/release.sh` with optional Apple Developer ID signing + `xcrun notarytool` notarization, and Homebrew tap templates (`packaging/homebrew/`).
