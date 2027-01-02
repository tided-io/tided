# DR-007: Time-based and event-based freshness model, packed bitmasks, and policy-gate export

**Date:** 2026-12-19. **Status:** draft (open for collaborator review), and built for the most part
([What is built](#what-is-built)). **Maintainer:** veronaimars.
**Catalyst:** Design proposals 1, 2, and 6 by `@kitsumiko` (PR #8) and retry-backoff work (PR #3).

## Question

How should TIDED define and log **freshness** across both time-based schedules and event-based
page-change triggers, how should active source windows and dead-page recovery work cleanly in core,
and how should optional `graphula/v1` policy gates unify first-time catch-up, time-based,
event-based, forced, and material-change decisions without bloating the open binary?

## Context

- Today `store.Stale` (`internal/store/store.go`) collapses multiple distinct facts into a single
  boolean: last verification time (`fresh_as_of`), last error presence, content age, active source
  hours, and whether an upstream index or sitemap invalidated a specific page.
- As `@kitsumiko` showed in PR #8 (`time-fields.md`, `fetch-outcomes-source-health.md`,
  `calendar-freshness-source-fallback.md`), collapsing those signals causes real errors:
  1. A page verified one minute ago can hold a report dated months earlier (`fresh_as_of` recent,
     publisher content old).
  2. Audits and back-testing require an immutable per-version `knowable_at` (first keeper
     observation), never a publisher date that can be backdated or omitted.
  3. On multi-page sites, blindly re-crawling every page on every tick wastes bandwidth and smears
     timestamps across unrelated pages; conversely, walking lightweight "corridor" signals
     (`sitemap.xml`, feeds, hub link diffs, HTTP headers, site metadata) lets TIDED refresh only
     the pages whose nodes or edges changed.
  4. A `404` is not automatically a permanent death sentence: it is a relocation/liveness signal
     that connects directly to TIDED's discovery layer (`tided discover -mode relocate`).
- Treating freshness as a first-class, composable contract is a core differentiator of TIDED. Under
  [DR-002](DR-002-go-daemon-and-worker-boundary.md) and
  [DR-003](DR-003-open-source-scope-and-contracts.md), simple manifests (`schedule = "2h"`,
  `schedule = "24h"`) must continue working out of the box with zero external dependencies.

## Options

1. **Keep wall-clock `schedule` + boolean `stale` only.**
   - *Cost of being wrong:* agents cannot tell quiet vs broken vs off-hours vs event-invalidated
     sources apart, and multi-page modules either over-crawl or report misleading timestamps.
2. **Hard-code domain freshness rules and heavy schedulers directly inside `tided`.**
   - *Cost of being wrong:* bloats core with brittle rule flags and violates
     [DR-006](DR-006-structural-capture-and-policy-export.md) (TIDED measures honest facts; optional
     policy graphs evaluate domain verdicts).
3. **Separate Time-Based Freshness and Event-Based Freshness cleanly on one additive envelope and
   index schema, compile active windows into compact packed bitmasks, route `404` through discovery
   recovery before marking permanent failure, and export deterministic features to optional
   `graphula/v1` gates.**
   - *Cost of being wrong:* low; all fields are additive (`omitempty`), existing manifests remain
     valid, and casual users get clean built-in defaults with zero extra binaries.

## Proposed decision (Option 3)

### 1. Three independent clocks (per-path truth + honest multi-page span)

Every stored path inside `versions/<id>/index.json` carries its own timestamps (never fabricated,
never copied from another clock or another page):

- **`fresh_as_of` (existing):** last successful keeper verification of this node (`200` or `304`).
- **`source_as_of` + `source_as_of_basis` (new):** publisher-declared time (`last-modified`,
  `feed-updated`, `item-max`, `sitemap-lastmod`, `reader-meta`, or `none`). Unparseable, future, or
  constant-echo dates yield `basis = "none"` and omit `source_as_of`.
- **`knowable_at` (new):** immutable first-observation time persisted in `index.json` (`observed_at`),
  providing a look-ahead-safe visibility boundary for audits and replay.

For single-path reads (`tided_read -path ...` or `resources/read`), the envelope reports that exact
path's timestamps. For whole-module summaries on multi-path modules (`pages`, `folder`), TIDED
reports the honest span (`source_as_of` tagged `basis = "path-max"`, alongside `source_as_of_oldest`
and `paths_undated`) rather than presenting one page's date as the age of every page.

### 2. Typed outcomes, `404` discovery recovery, and `silent` detection

- Workers classify every attempt into one explicit outcome: `changed`, `unchanged`,
  `failed_retryable`, `failed_permanent`, or `failed_config` (unknown failures default to
  `failed_retryable`, never success).
- **`404` healing rule:** an HTTP `404` does not immediately mark a source `failed_permanent`. It
  emits a relocation/liveness signal feeding `tided discover -mode relocate` (and any configured
  liveness policy); a module transitions to `failed_permanent` only after relocation/liveness
  recovery confirms no live replacement (or on explicit `410 Gone` with no recovery candidate).
- `state.json` (locked via `state.lock`) keeps a bounded `health` record reusing the existing
  `RobotsReport.Outcome` values in `internal/fetch/fetch.go` (`explicit_allow`, `explicit_disallow`,
  `absent`, `html_non_robots`, `http_error`, `network_error`) rather than a second robots vocabulary.
- **`silent` is distinct from `stale`:** a healthy source returning `unchanged` past its expected or
  observed cadence sets `silent: true` without marking the source broken.

### 3. Time-based active windows: packed 63-bit bitmasks and `background_refresh`

Two independent knobs stay strictly separate:

- **Refresh cadence (`schedule`):** how often TIDED checks when active. Completely unconstrained
  (for example `1s`, `10s`, `15m`, `2h`, `24h`). The bitmask never caps polling frequency.
- **Active window (`[module.freshness]`):** optional `timezone`, `days`, `hours`, `closed` dates,
  `fresh_for`, and `hold_for`. Absent means always active (24x7 wall clock).
- **Off-hours behavior:** when the active window is closed, TIDED **does not poll** the origin and
  holds the last good snapshot as `fresh`. Operators who explicitly want slower off-hours catch-up
  configure an optional **`background_refresh`** cadence (for example `schedule = "15m"` active,
  `background_refresh = "6h"` closed; omitted means zero off-hours hits).

At load time, TIDED compiles the active window and flags into one compact non-negative 64-bit word
(`uint64`, bit `63` always `0` for signed `int64` compatibility):

| Bits | Width | Meaning |
| :--- | :--- | :--- |
| `0..7` | 8 bits | Header option flags: `bit 0` window enabled (`0` = 24x7), `bits 1..2` slot resolution (`00` = 48 half-hours, `01` = 24 hours, `10` = quarter-hour companion mask, `11` = exact second-level range), `bit 3` opt-in `hold_on_transient_error` (`0` = fail-closed `stale: true`), `bit 4` opt-in `allow_fallback_mirror`, `bits 5..7` reserved (`0`) |
| `8..14` | 7 bits | Active weekdays (`Sun=0` through `Sat=6`, e.g., Mon-Fri = `0b0111110`) |
| `15..62` | 48 bits | Active time-of-day slot bits (at default 30-min resolution: `00:00-00:30` through `23:30-24:00`; `09:30-16:00` = bits `19..31`) |
| `63` | 1 bit | Reserved `0` (always non-negative `int64`) |

Optional date exceptions (`12-bit` month mask, `31-bit` day-of-month mask, sorted `closed` dates)
stay omitted when unused. Built-in freshness tiers count active time only: `fresh`, `stale_held`,
and `missing`. Both transient-error holding (`bit 3`) and ordered mirror fallback (`bit 4`, with
serving-source provenance) remain strictly opt-in so fail-closed defaults never weaken silently.

### 4. Event-based freshness and corridor change-detection subgraph (Phase 2 of Freshness)

To avoid re-crawling every leaf page on multi-page sources, TIDED separates **corridor change
detection** from full leaf fetches via a lightweight local dependency subgraph (hub/trigger nodes
such as `sitemap.xml`, RSS/Atom feeds, hub link pages, site metadata, or external liveness hooks
linked by edges to leaf paths):

- **Timestamp logging for events (never overwrites `fresh_as_of`):** each affected node records
  `invalidated_at` (RFC3339 timestamp when an upstream event fired), `invalidated_by` (edge or
  trigger cause, such as `"edge:sitemap.xml"` or `"404:relocate"`), and a monotonic `event_seq`.
- **Unified freshness invariant:**
  - `stale_by_time`: `active_age(fresh_as_of) > fresh_for`
  - `stale_by_event`: `invalidated_at > fresh_as_of`
  - A node is `fresh` only when neither `stale_by_time` nor `stale_by_event` holds.
- Surgical refresh of an invalidated leaf advances `fresh_as_of` past `invalidated_at`, clearing
  `stale_by_event` while preserving the causal audit record (`verified_for_event`) and advancing
  `knowable_at` only if content actually changed.
- **Pluggable trigger seam:** core ships zero-infrastructure local detectors (`sitemap.xml`, feeds,
  hub link diffs, HTTP headers, site metadata, `404` relocate); external liveness or change
  detectors attach over the exact same invalidation event contract.

### 5. Unified Graphula policy gate (`tided features` / `tided gate`)

Extending [DR-006](DR-006-structural-capture-and-policy-export.md), `tided features` exports exact
integer and `null`-honest rows covering all five trigger modes: **first-time catch-up**,
**time-based**, **event-based**, **forced**, and **material-change** (active mask, `active_now`,
`fresh_age_s`, `active_age_s`, `source_age_s` / `source_age_oldest_s` / `paths_undated`,
`knowable_age_s`, `stale_by_event`, `event_seq`, `consecutive_failures`, `silent`, `robots_outcome`,
`fetch_outcome`, and version diff counts).

Operators who install `graphula` (or optional `graphula-lookup` over the same `graphula/v1` JSONL
contract) can run deterministic 3-valued freshness, liveness, and materiality policies
(`tided gate -graph <path>`) with zero compile-time dependency:

- **Partial-query early exit:** unobserved dates (`source_age_s = null`) route explicitly through
  `unresolved` or prove early-exit when known coordinates already lock the verdict (skipping
  unnecessary leaf fetches).
- **Coarse-date uncertainty:** date-only headers (for example `YYYY-MM-DD`, representing a bounded
  uncertainty interval) can be evaluated via box-through-cliff checks without false certainty.
- **Triage and replay:** cliff-band ranking surfaces modules closest to a freshness threshold,
  `v1 -> v2` atlas diffs audit policy blast radius before rollout, and verdicts replay identically
  over historical `knowable_at` snapshots.

## Consequences

- Time-based freshness (Part 1-3) ships first as an additive schema layer; event-based subgraph
  invalidation (Part 4) builds cleanly on the exact same per-path `index.json` and envelope.
- Existing `tided.toml` manifests keep working unchanged with zero mandatory external dependencies.
- Canonical schemas publish to `tided-io/tided-spec/schemas/freshness/`.

## What is built

The code followed this draft before its review. What the review changes here is changed there too.

- **Part 1:** `source_as_of` with its basis, for a source of one page, file or feed. A version has the
  time it was captured as `captured_at`, in place of `knowable_at`. Not built: the basis
  `sitemap-lastmod`, and dates for the paths of a module of several pages (`path-max`,
  `source_as_of_oldest`, `paths_undated`).
- **Part 2:** the typed outcomes ([typed fetch results](../design/typed-fetch-results.md)), `silent`,
  and after a `404` or `410` the likeliest new address as `relocation_hint`. A `404` is
  `failed_permanent` at once and does not wait for that search. Not built: the `health` record.
- **Part 3:** the active window, the three tiers, `background_refresh` and `hold_on_transient_error`.
  `allow_fallback_mirror` is accepted and does nothing.
- **Part 4:** `tided corridor check` with its detectors (headers, sitemap, feed, hub) and
  `tided invalidate`, which set `invalidated_at`, `invalidated_by` and `event_seq` for a module as a
  whole. Both are commands; the daemon starts no detector by itself. Not built: nodes for the pages of
  a module, and `verified_for_event`.
- **Part 5:** the window, the ages, the tier and the trigger of a module in `tided features`, for
  `tided gate`. `policy_graph` is accepted in a manifest and does nothing. Not exported:
  `source_age_oldest_s`, `paths_undated`, `knowable_age_s`, `event_seq`, `robots_outcome`,
  `fetch_outcome` and the counts of a diff. Of the triggers, a forced fetch and a material change
  have none.

[Kept Sources](../user/kept-sources.md) is the user's side of parts 1 to 3.

## Feedback invited (`@kitsumiko` and `@tided-io/open-source-leadership`)

Before DR-007 is locked, we specifically invite feedback on:

- **Missed requirements or real-world failure modes** in the three-clock, `404 -> discover`, or
  `invalidated_at > fresh_as_of` event-logging model.
- **Additional use cases** for active windows, `background_refresh`, or corridor change-detection
  detectors that this contract would fail to express cleanly.
- **Schema and feature-row gaps** needed for clean `tided-io/tided-spec` definitions and `graphula`
  freshness/liveness policy graphs.
