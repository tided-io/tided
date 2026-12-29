# Bounded Source Discovery, Relocation Recovery, and Goal-Directed Digging (`tided discover`)

> Status: implemented local slice (M2.8, fixture-tested via `hack/acceptance/discovery.sh`). Builds directly on
> [page-components.md](page-components.md), [crawler-core-modes.md](crawler-core-modes.md),
> [pluggable-drivers.md](pluggable-drivers.md), [formula-policy-gates.md](formula-policy-gates.md),
> and [statutory-source-monitoring.md](statutory-source-monitoring.md). Follows
> [DR-001](../decisions/DR-001-independent-and-clean-room.md),
> [DR-002](../decisions/DR-002-go-daemon-and-worker-boundary.md),
> [DR-003](../decisions/DR-003-open-source-scope-and-contracts.md), and
> [DR-006](../decisions/DR-006-structural-capture-and-policy-export.md).

## 1. Purpose

Maintaining known URLs in `tided.toml` solves freshness *after* an operator knows the exact source
endpoint. In practice, operators, downstream verification pipelines, and assistant bots start from
an incomplete surface and face three recurring discovery questions that a shallow single-page
scrape does not answer:

1. **Where is the authoritative data?** Given a domain, portal root, or page URL, find machine-readable
   and low-noise surfaces (`robots.txt` `Sitemap:` trees, RSS/Atom/JSON `<link rel="alternate">`
   feeds, `llms.txt` / OpenAPI / `.well-known` pointers, download indexes, and doc prefixes) and
   diagnose thin client-rendered JavaScript shells before wiring a fragile module.
2. **Where did it go?** When a previously monitored URL returns `404`/`410`, permanently redirects
   (`301`/`308`) across a redesign, or collapses to zero links, trace redirects and probe parent
   indexes and sitemaps to propose ranked relocation candidates with verifiable evidence — without
   ever silently mutating `tided.toml`.
3. **Can it dig deeper than a general scrape?** Starting from one or more seed URLs, descend
   selectively under strict politeness, depth, page, and origin bounds — prioritizing pagination
   (`rel="next"`), `<main>`/`<article>` index tables, linked primary artifacts, and non-executing
   static JS endpoint hints over boilerplate navigation chrome.

`tided discover` delivers all three as one deterministic, read-only CLI primitive emitting
`tided.discovery/v1` JSON (plus optional starter `tided.toml` proposals via `-emit-toml`). It is
strictly **not** a global web search engine; open-web keyword search remains an optional upstream
input under operator control.

## 2. Clean-Room Standards Basis

- `robots.txt` (`Sitemap:` and crawl policy): RFC 9309, <https://www.rfc-editor.org/rfc/rfc9309>.
- Sitemap XML and Sitemap Index format: Sitemaps XML 0.9, <https://www.sitemaps.org/protocol.html>.
- HTML link relations (`alternate`, `canonical`, `next`, `prev`): WHATWG HTML Living Standard,
  <https://html.spec.whatwg.org/multipage/links.html#linkTypes>, and RFC 8288,
  <https://www.rfc-editor.org/rfc/rfc8288>.
- Atom Syndication Format: RFC 4287, <https://www.rfc-editor.org/rfc/rfc4287>.
- HTTP redirection (`301`/`302`/`307`/`308`) and `404`/`410` semantics: RFC 9110,
  <https://www.rfc-editor.org/rfc/rfc9110#section-15.4>.
- Well-known URIs: RFC 8615, <https://www.rfc-editor.org/rfc/rfc8615>.

## 3. CLI Surface and Three Composable Modes

```sh
tided discover [flags] <seed-url>...
tided discover -query "<topic>" -search brave|google|searxng|<slug> [flags]
tided discover -project <name> -module <name> [flags]
```

| Flag | Default | Bounds / Behavior |
|---|---|---|
| `-mode` | `surface` | `probe` (atomic 1-URL observation, zero recursive fetches), `surface` (map authoritative endpoints), `relocate` (recover moved/404 target), `dig` (goal-directed bounded descent) |
| `-query` | `""` | Optional topic/keyword query (`<=512` bytes) to find ephemeral seed URLs via `-search` before probing |
| `-search` | `""` | BYOK search provider for `-query`: `brave`, `google` (`google-cse`), `searxng`, or strict external slug (`tided-search-<slug>`) |
| `-search-limit` | `5` | Maximum validated seed URLs passed from `-query` into discovery (`1`..`20` hard ceiling) |
| `-search-only` | `false` | Emit canonical `tided.search/v1` JSON seed list without fetching target websites |
| `-json` | `true` | Emit canonical `tided.discovery/v1` JSON on `stdout` |
| `-emit-toml` | `false` | Emit a ready-to-review `tided.toml` candidate block (never writes or mutates files on disk) |
| `-max-depth` | `2` | Maximum hop depth for `-mode dig` (`0`..`5` hard ceiling) |
| `-max-pages` | `25` | Maximum HTTP document fetches across the run (`1`..`100` hard ceiling) |
| `-max-sitemaps` | `5` | Maximum sitemap XML documents expanded (`0`..`20` hard ceiling) |
| `-max-bytes` | `4MB` | Per-fetch body ceiling (same enforcement as `bytes_per_fetch`) |
| `-host-interval` | `250ms` | Minimum per-origin delay; raised by `robots.txt` `Crawl-delay` (fails closed over `60s`) |
| `-same-origin` | `true` | Restrict descent to seed origin(s) unless hosts are explicitly allowlisted via `-allow-host` |
| `-allow-host` | `""` | Comma-separated additional permitted hosts (strictly operator-supplied; page content can never widen it) |
| `-match` | `""` | Optional Go RE2 regex prioritizing matching URLs, link labels, or artifact paths in `-mode dig` |
| `-artifact-ext` | `""` | Optional comma-separated target extensions (for example `.pdf,.zip,.xml,.json`) recorded as artifact leads without pulling multi-MB binaries into text |
| `-driver` | `http` | Built-in `http`, built-in `chrome` (fails closed when absent), or strict external driver slug (`^[a-z0-9][a-z0-9_-]{0,31}$`) |
| `-timeout` | `60s` | Total wall-clock budget for the discovery run (`5s`..`300s`) |

### 3.0 Atomic Single-URL Probe (`-mode probe`) & Composable Escalation

When an operator, external agent (Claude Code, Codex, Antigravity, or a local model), or formula
policy gate wants to choose its own escalation path instead of running TIDED's built-in maneuvers:

1. **Strictly 1 `/robots.txt` + 1 target fetch:** `-mode probe` never expands sitemaps, never probes
   conventional feeds, never walks parent directories on `404`, and never descends child links.
2. **Honest `robots.txt` outcome telemetry:** `robots` reports `status`, `content_type`, and
   `outcome` (`explicit_allow`, `explicit_disallow`, `absent`, `html_non_robots`, `http_error`,
   `network_error`) so WAF HTML challenge pages or `403`/`5xx` errors on `/robots.txt` are never
   confused with an explicit `Disallow:` rule or a clean allow.
3. **Stateless formulaic piping (`tided gate -input -`):** pipe null-honest probe features straight
   into an external `graphula` binary using
   [examples/policy-gate/discovery-escalation.graphula.json](../../examples/policy-gate/discovery-escalation.graphula.json):

```sh
tided discover -mode probe -features https://example.org/app/collection/USCODE \
  | tided gate -input - -graph examples/policy-gate/discovery-escalation.graphula.json -output action
```

### 3.1 Mode 1 — Surface Discovery (`-mode surface`)

Given a seed URL or domain root, the isolated discovery worker executes one polite bounded pass:

1. **Robots & sitemaps:** fetch `/robots.txt` (RFC 9309), extract `Sitemap:` directives (or probe
   `/sitemap.xml` when allowed), and expand up to `-max-sitemaps` XML sitemaps/indexes without
   exceeding `-max-bytes`.
2. **Seed capture & structural inspection:** fetch the seed URL with `redirect_trace` active
   (recording `3xx` hops, sorted `set_cookie_names` only, `<meta http-equiv="refresh">`, and
   static JS redirect indicators) and extract clean-room HTML5 `pagecomp` components (`text`,
   `links`, `tables`, `controls`, `frames`, `scripts`, `script_syntax`).
3. **Alternate & machine-readable discovery:** collect `<link rel="alternate">` (RSS, Atom, JSON
   Feed), `<link rel="canonical">`, `rel="next"` pagination, and optional well-known endpoints
   (`/llms.txt`, `/openapi.json`, `/.well-known/security.txt`) when permitted by `robots.txt`.
4. **Thin JS-shell diagnosis & conditional-GET probe:** flag `thin_spa_shell: true` when an HTML
   page has less than 400 bytes of visible text, at most two links and a script a browser runs (for
   example a client-rendered collection portal), and record whether candidate endpoints return
   `ETag` or `Last-Modified` on `hop == 0`. The scripts are counted as in
   [typed-fetch-results.md](typed-fetch-results.md) §3.4.
5. **Candidate ranking & `tided.toml` synthesis:** classify each candidate (`feed`, `sitemap`,
   `links_index`, `page`, `pages_prefix`, `raw_artifact`, `api_hint`), recommend the lowest-noise
   TIDED `shape`, and optionally print reviewable `[[module]]` blocks with `-emit-toml`.

### 3.2 Mode 2 — Relocation Recovery (`-mode relocate`)

Triggered explicitly (`tided discover -mode relocate <url>` or `-project P -module M`) or surfaced
automatically when `-mode surface` hits `404`/`410`, permanent `301`/`308` redirection, or
link-count collapse against a stored baseline:

1. **Permanent redirect trace:** if the seed permanently redirects (`301`/`308`), record the final
   verified URL, status, `content_type`, and `sha256` as a high-confidence `redirect_permanent`
   relocation candidate.
2. **Parent-path & sitemap recovery on `404`/`410`:** walk up parent path segments on the same
   origin (for example `/download/download.shtml` → `/download/` → `/`) and search expanded
   sitemap URLs and parent `<a href>` / `<link rel="alternate">` entries.
3. **Deterministic similarity scoring (zero LLM required):** score candidates using path-stem /
   basename token overlap (e.g. `download.shtml` ↔ `download.html`), anchor label overlap,
   same-prefix locality, and matching content type.
4. **Fail-closed proposal only:** return ranked `relocation_candidates[]` with explicit
   `match_signals[]` and `evidence_sha256`. Discovery never rewrites `tided.toml` or `manifest.json`
   automatically; the operator or downstream review pipeline decides whether to adopt the new URL.

### 3.3 Mode 3 — Goal-Directed Bounded Digging (`-mode dig`)

Designed to go past a shallow single-page scrape while remaining polite, bounded, and verifiable:

1. **Structural link prioritization:** instead of breadth-first scraping navigation chrome, rank
   frontier URLs deterministically by:
   - Priority 1: explicit pagination links (`<link rel="next">`, `<a rel="next">`) and declared
     feeds/sitemaps matching `-match`.
   - Priority 2: links inside `<main>`, `<article>`, or structured `<table>` rows (`pagecomp`
     `tables` + `links`) rather than stripped `<nav>`/`<footer>`/`<aside>` boilerplate.
   - Priority 3: linked primary artifacts matching `-artifact-ext` (recorded with metadata and
     bounded `sha256` without overflowing text context).
2. **Non-executing static JS endpoint hints:** scan `pagecomp` `script_syntax` string literals
   (without executing JavaScript) for same-origin or allowlisted endpoint patterns (`/api/`,
   `/rss/`, `/v[0-9]+/`, `.json`, `.xml`) and report them in `api_hints[]` along with their
   exact `[byte_start, byte_end)` script span.
3. **Explicit escalation signaling:** when a descended page exhibits a thin JS shell, blocked
   `frame_gaps`, or unresolved `api_hints`, emit structured `escalation_hints[]` (for example
   `browser_render`, `browser_xhr`, `external_driver`) rather than silently returning empty prose.
4. **Hard frontier ceilings:** stop cleanly at `-max-depth`, `-max-pages`, `-max-bytes`, or
   `-timeout`, recording every tripped ceiling explicitly in `limits_hit[]` so consumers know
   whether the map is exhaustive or bounded.

### 3.4 Optional BYOK Ephemeral Seed Search (`-query` + `-search`, `tided.search/v1`)

When an operator or assistant starts from a topic rather than a known URL, `-query` + `-search`
runs a bounded pre-discovery seed lookup using the operator's own API key, a self-hosted SearXNG
instance, or a pluggable external search adapter — then feeds ONLY validated seed URLs into
`tided discover`:

| Provider | Endpoint / Wiring | Operator Env Vars | Notes |
|---|---|---|---|
| `brave` | Brave Search Web API (`https://api.search.brave.com/res/v1/web/search`) | `TIDED_SEARCH_BRAVE_API_KEY` (or `BRAVE_API_KEY`) | Sends `X-Subscription-Token`; discards third-party snippets so only primary-source fetches enter TIDED |
| `google` (`google-cse`) | Google Programmable Search JSON API (`https://www.googleapis.com/customsearch/v1`) | `TIDED_SEARCH_GOOGLE_API_KEY` (or `GOOGLE_API_KEY`) + `TIDED_SEARCH_GOOGLE_CX` (or `GOOGLE_CSE_CX`) | Single call per query (`num` capped at `10`); query-param credentials scrubbed from all transport errors |
| `searxng` | Self-hosted SearXNG JSON API (`<url>/search?format=json`) | `TIDED_SEARCH_SEARXNG_URL`, optional `TIDED_SEARCH_SEARXNG_TOKEN` | Fails closed on missing URL or HTTP `403` (`format=json` disabled) |
| `<slug>` | External executable (`$TIDED_SEARCH_<UPPER_SLUG>` or `tided-search-<slug>` on `PATH`) | Scoped `TIDED_SEARCH_<UPPER_SLUG>_*` only | Runs in an empty temp dir with `$TIDED_HOME`, `$HOME`, and sibling provider keys withheld (`tided.search/v1` stdin/stdout JSON) |

Safety invariants on seed search:
- **Zero HTML SERP scraping:** TIDED never drives a browser to scrape search-engine HTML pages or bypass anti-bot/CAPTCHA gates.
- **Zero snippet retention:** third-party search snippets/descriptions are dropped immediately; only validated `http`/`https` seed URLs cross into `discover-worker` (which then probes the authoritative primary origins directly).
- **Credential isolation:** search API keys stay strictly in the pre-discovery search step and are never passed into `discover-worker` or `fetch-worker`. Authenticated API calls refuse HTTP redirects so credentials cannot be bounced cross-origin.
- **SSRF & URL hygiene:** non-`http(s)` schemes, userinfo URLs, cloud metadata/link-local addresses (`169.254.0.0/16`, `fe80::/10`, `metadata.google.internal`, `0.0.0.0`), and loopback/RFC 1918 IP literals (unless `TIDED_SEARCH_ALLOW_LOCAL=1` is explicitly set for local or private-network fixtures) are dropped and counted in `filtered_out`.
- **Multi-seed probing:** `-mode surface` and `-mode dig` probe every selected seed across origins under the shared `-max-pages`, `-max-sitemaps`, and `-timeout` bounds, so one unreachable search result never aborts discovery on the remaining seeds.

## 4. Artifact Contract (`tided.discovery/v1`)

```json
{
  "schema": "tided.discovery/v1",
  "mode": "surface",
  "seed_urls": ["https://example.org/app/collection/USCODE"],
  "driver": "http",
  "robots": {
    "origin": "https://example.org",
    "allowed": true,
    "crawl_delay_ms": 0,
    "sitemaps": ["https://example.org/sitemap_index.xml"]
  },
  "diagnosis": {
    "initial_status": 200,
    "final_url": "https://example.org/app/collection/USCODE",
    "thin_spa_shell": true,
    "visible_text_bytes": 112,
    "static_link_count": 0,
    "frame_gap_count": 0
  },
  "candidates": [
    {
      "url": "https://example.org/rss/uscode.xml",
      "kind": "feed",
      "recommended_shape": "feed",
      "discovered_via": "link_alternate",
      "etag_supported": false,
      "last_modified_supported": true,
      "content_type": "application/rss+xml",
      "sha256": "a1b2c3..."
    }
  ],
  "relocation_candidates": [],
  "api_hints": [
    {
      "url": "https://example.org/api/v1/collections/USCODE.json",
      "source_url": "https://example.org/app/collection/USCODE",
      "discovered_via": "static_script_literal"
    }
  ],
  "escalation_hints": ["use_discovered_feed", "browser_xhr_optional"],
  "nodes": [],
  "edges": [],
  "limits_hit": []
}
```

Every `tided.discovery/v1` document is canonical JSON with sorted keys and deterministic ordering
of `candidates`, `relocation_candidates`, `api_hints`, `nodes`, and `edges`, and omits wall-clock
timestamps from content-hashed fields so downstream consumers and policy gates can diff discovery
snapshots reliably.

## 5. Security, Isolation, and Policy-Gate Seams

1. **Subprocess isolation (`R-17` / `DR-002`):** all network probes run inside the isolated
   `tided fetch-worker` (or external `tided-driver-<slug>`) subprocess with stripped environment
   (`$TIDED_HOME` and `$HOME` withheld), empty temp working directory, and bounded pipes.
2. **External discovery & browser driver contract (`R-50` / `DR-003`):** operator-installed external
   drivers selected via `-driver <slug>` resolve strictly via `$TIDED_DRIVER_<UPPER_SLUG>` or
   `tided-driver-<slug>` on `PATH` (never repository paths) and return the same `tided.discovery/v1`
   JSON schema. This allows lightweight headless engines (including CDP-capable Rust/Zig headless
   browsers such as OxiBrowser, Obscura, Lightpanda, or Servo/Verso, as well as Playwright/Selenium)
   and deeper browser XHR/GraphQL capture engines to attach cleanly outside `tided-io/tided`
   without bundling Chromium into the static Go binary.
3. **Hop-0 conditional validator and redirect invariants:** discovery preserves TIDED's strict
   `hop == 0` conditional-GET scope, refuses `https`-to-`http` downgrades, strips all `Set-Cookie`
   values (keeping sorted names only), and enforces `robots.txt` on every hop and sitemap origin.
4. **Untrusted-input isolation:** page HTML, `robots.txt` `Sitemap:` entries, and JS literals can
   never widen `-allow-host`, raise `-max-pages`/`-max-depth`, mutate `tided.toml`, or trigger
   command execution.
5. **Deterministic policy-gate projection (`DR-006` / `R-50`):** discovery signals
   (`thin_spa_shell`, `feed_count`, `sitemap_count`, `relocation_count`, `js_api_hint_count`,
   `frame_gap_count`) export cleanly as `graphula/v1` JSONL inputs with honest JSON `null` for
   unobserved dimensions so `tided gate` can drive deterministic escalation rules outside model
   weights. The row also carries the circumstance `robots_policy` (`enforced`, or
   `operator_opt_out` when any fetch of the run skipped a `robots.txt` check under the operator
   opt-out, DR-011), and the report carries the same mark in `robots.policy`, so a graph and a
   reader can tell counts gathered that way from the rest.

## 6. Acceptance Criteria (`hack/acceptance/discovery.sh`)

Offline loopback fixture tests (zero internet dependency, zero leaked processes):

1. **JS-shell surface discovery:** seed page with empty `<div id="root"></div>`, `<script>`
   containing `/api/v1/releases.json`, `<link rel="alternate" type="application/rss+xml">`, and
   `robots.txt` `Sitemap:` → `tided discover -mode surface` sets `thin_spa_shell: true`, discovers
   the RSS feed and sitemap, records the static `api_hints[]` entry, and `-emit-toml` produces a
   valid parseable `tided.toml` recommending `shape = "feed"`.
2. **404 relocation recovery:** legacy URL `/download/download.shtml` returning HTTP `404` while
   parent `/download/` and `/sitemap.xml` link to `/download.html` → `tided discover -mode relocate`
   returns `/download.html` as top-ranked `relocation_candidates[0]` with `match_signals` and
   modifies zero files in the project directory.
3. **Goal-directed bounded digging:** multi-page fixture with `<nav>` noise links, `<main>` archive
   table, `rel="next"` pagination, a `robots.txt`-disallowed `/private/` path, and an external
   unlisted host → `tided discover -mode dig -max-depth 2 -max-pages 5 -match "release"` descends
   pagination and matching `<main>` rows, skips `/private/` and unlisted external hosts, enforces
   `-max-pages`, and records tripped limits in `limits_hit[]`.
4. **External driver fail-closed & isolation:** `-driver missing-slug` fails closed with
   `errored: driver missing-slug not installed`; a fixture external discovery driver runs with
   stripped env (`$TIDED_HOME` absent) and valid `tided.discovery/v1` output.
5. **BYOK ephemeral seed search (`R-51`):** loopback Brave, Google CSE, SearXNG (`200` + `403`),
   and isolated external `tided-search-<slug>` adapters prove snippet non-retention, credential
   non-leak into `discover-worker`, SSRF/metadata filtering, `-search-only` `tided.search/v1`
   output, and end-to-end `-query` → multi-seed discovery → `-emit-toml` → `tided sync -once`.
