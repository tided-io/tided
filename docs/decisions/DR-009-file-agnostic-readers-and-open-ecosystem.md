# DR-009: File-agnostic Reader interface, Merkle version storage, and open plugin repositories

**Date:** 2026-12-19. **Status:** draft (open for collaborator review), and built for the most part
([What is built](#what-is-built)). **Maintainer:** veronaimars.
**Catalyst:** Design proposals 4 and 5 (`version-history-and-removals.md`, `structured-document-lenses.md`)
by `@kitsumiko` (PR #8) and per-module `keep_versions` retention (PR #4).

## Question

How should TIDED improve reading non-HTML formats (PDF, CSV, large JSON) and version-to-version
diffs without turning the core keeper into a monolithic document-conversion binary, and how should
open-source plugins and wire schemas be organized across `tided-io` repositories?

## Context

- Retrieval is TIDED's primary job, yet reading non-HTML sources today has two clear limits:
  1. PDFs and binary documents are withheld as `"binary": true, "content": ""` (digest and MIME only),
     so TIDED can report that a PDF changed but cannot surface its bounded text or metadata.
  2. Large CSV and JSON payloads are stored raw as whole files, so cosmetic or irrelevant column
     churn creates noisy new versions and burns agent read budgets.
- On storage, PR #4 implemented `keep_versions` pruning, while each retained version still stores a
  full copy of every blob (`versions/<timestamp>/blobs/<sha256>`). As `@kitsumiko` noted in PR #4
  and Proposal 4, version history reads (`tided_versions`, `as_of`, `tided_diff`) and multi-page
  modules benefit directly from shared content-addressed blobs and fast path-level diffing.
- Under [DR-002](DR-002-go-daemon-and-worker-boundary.md) and
  [DR-003](DR-003-open-source-scope-and-contracts.md), `tided-io/tided` must remain a lean,
  `CGO_ENABLED=0` static Go binary with zero compile-time coupling to heavy PDF libraries or browser
  automation stacks.

## Options

1. **Bundle PDF parsers, Office readers, and browser drivers directly into `tided-io/tided`.**
   - *Cost of being wrong:* bloats the core binary, expands the attack surface inside the keeper
     process for hostile binary files, and risks breaking `CGO_ENABLED=0` cross-compilation.
2. **Leave non-HTML reading entirely to downstream callers outside TIDED.**
   - *Cost of being wrong:* forces every user and agent harness to re-download raw blobs and
     re-implement bounded extraction, change detection, and `source_as_of` parsing.
3. **Define one file-agnostic Go `Reader` interface in `tided` core (with small stdlib readers),
   run heavy or risky extractors out-of-process from `tided-io/tided-plugins`, publish canonical
   contracts in `tided-io/tided-spec`, and move version storage to a lightweight shared-blob Merkle
   layout.**
   - *Cost of being wrong:* low; zero compile-time dependency between repositories, process isolation
     protects the keeper from hostile inputs, and storage evolution stays backward-compatible with
     existing snapshots.

## Proposed decision (Option 3)

### 1. File-agnostic Go `Reader` / lens interface (`internal/reader`)

All content extraction behind retrieval converges on one small Go interface:

```go
type Input struct {
    Bytes    []byte
    MIMEType string
    URL      string
    Options  map[string]any // bounded caps: max_pages, max_rows, columns, sort_by, select
}

type Output struct {
    Text           []byte            // canonical deterministic text hashed for change detection
    MIMEType       string            // output MIME (text/plain, application/json, etc.)
    SourceAsOf     string            // optional RFC3339 source-declared timestamp (DR-007)
    SourceAsOfKind string            // e.g. "reader-meta" or "none"
    Sections       []Section         // optional byte-span index (PDF pages, CSV headers, JSON paths)
    Truncated      bool
    Coverage       map[string]string // honest per-dimension coverage (DR-006 pattern)
}

type Reader interface {
    Name() string
    Read(ctx context.Context, in Input) (Output, error)
}
```

- **Built-in stdlib readers in `tided` core (zero new third-party deps):**
  - `html` / `pagecomp` (existing HTML5 extraction unified behind the interface)
  - `csv` (stdlib `encoding/csv`: column projection, optional deterministic row sort, row/byte cap)
  - `json-select` (stdlib `encoding/json`: key/path projection, deterministic indentation, size cap)
- **Isolated external readers (`tided-reader-<slug>`):**
  - Any heavy or hostile-input format (starting with `pdf`) implements the exact same contract over
    JSON stdin/stdout inside a stripped-env, temp-workdir, bounded-pipe child process (resolved
    fail-closed via `$TIDED_READER_<UPPER_SLUG>` or `tided-reader-<slug>` on `PATH`, never manifest
    paths).
  - Extracted canonical text is stored as the module's default `index` path (hashed for change
    detection), with optional `keep_raw = true` storing the original binary artifact as a sibling
    `raw.<ext>` path. A reader failure never overwrites a previously stored good version.

### 2. Three decoupled open-source repositories (`tided-io`)

- **`tided-io/tided`** (Apache-2.0): Lean `CGO_ENABLED=0` keeper binary, `internal/reader`
  interface, stdlib readers, freshness engine, versioned store, CLI, and MCP server. Compiles
  standalone with zero dependency on sibling repos.
- **`tided-io/tided-plugins`** (Apache-2.0): Standalone external plugin binaries implementing TIDED's
  wire contracts: `readers/` (first target: `tided-reader-pdf`), `drivers/` (reference Playwright /
  Selenium `tided-driver-*`), and `search/` (community BYOK `tided-search-*`).
- **`tided-io/tided-spec`** (Apache-2.0): Canonical JSON Schemas and versioned contract fixtures for
  envelopes, freshness/health, `tided.toml`, `fetch-worker`, `reader`, `tided.search/v1`, and
  `tided.discovery/v1`.

### 3. Lightweight Merkle version storage, history reads, and diffs

- **Shared content-addressed blob pool:** Move per-module blobs from duplicated per-version folders
  (`versions/<id>/blobs/<sha256>`) to a shared per-module pool (`blobs/<sha256>`) while keeping
  readers backward-compatible with legacy per-version `blobs/` directories during migration.
- **Pure content root hash (Merkle tree commitment):** Each `versions/<id>/index.json` records
  `observed_at` (`knowable_at`), sorted `paths` (`path -> {sha256, bytes, mimeType, source_as_of, ...}`),
  and a deterministic `content_root_sha256` computed strictly over the canonical sorted
  `path:sha256` content pairs (Git-tree style: identical files always produce the exact same
  `content_root_sha256`, while timestamps and event metadata remain separate in `index.json`).
- **Crash-safe garbage collection:** `pruneModule` (under `state.lock`) removes expired version
  directories first (via `.trash-` rename), then sweeps only blobs in `blobs/` unreferenced by any
  remaining visible or `.pending-*` `index.json`.
- **Payoffs:**
  1. Unchanged pages across 50 versions of a 500-page `pages` module are stored once, not 50 times.
  2. Comparing any two versions (`tided_diff`) is O(changed paths) before touching disk blobs, and
     feeds exact diff counts (`diff_lines_added`, `items_removed`) directly into
     [DR-007](DR-007-freshness-model-and-policy-gates.md) materiality policies.
  3. Enables bounded history reads (`tided_versions`, `version` / `as_of` parameters on `tided_read`
     and `tided_grep`, stdlib line diffs in `tided_diff`, and deterministic per-module
     `removals.jsonl` for structured shapes like `feed` and `links`).

## Consequences

- `tided` stays fast to compile, small, and `CGO_ENABLED=0` across `darwin/arm64`, `linux/amd64`,
  and `windows/amd64`.
- Contributors can build PDF extractors, Playwright drivers, and format readers cleanly in
  `tided-io/tided-plugins` without risking core stability.
- Agent reading tools gain format-clean extraction, section/page targeting, and low-token version
  diffs over the exact same bounded budget and trust envelope.

## What is built

The code followed this draft before its review. What the review changes here is changed there too.

- **Part 1:** the interface with `csv`, `json-select` and the isolated external readers; `pdf`, `docx`
  and `xlsx` are in `tided-plugins`. The original file is stored under the path `raw`, without an
  ending. What a reader reports of itself (`Truncated`, `Coverage`, `Sections`) is not kept with the
  version, so a table cut at `max_rows` does not say so. HTML is read outside of the interface.
- **Part 2:** the three repositories.
- **Part 3:** the shared blobs, in one pool for all modules
  ([DR-010](DR-010-scale-engine-and-sharding.md)), `content_root_sha256`, `tided gc`, and versions,
  reads as of a date, diffs and removals over the command line and MCP. Not built: `observed_at` (a
  version's directory has its time as its name), a date for each path, `version` and `as_of` for
  `tided_grep`, and the counts of a diff as features.

[Kept Sources](../user/kept-sources.md) is the user's side of parts 1 and 3.

## Feedback invited (`@kitsumiko` and `@tided-io/open-source-leadership`)

Before DR-009 is locked, we invite feedback on:

- **Missed format or hostile-document edge cases** (encrypted or scanned PDFs, huge CSV headers,
  streaming/size caps, or section-index granularity for targeted agent reads).
- **Additional reader or plugin use cases** worth prioritizing in `tided-io/tided-plugins`.
- **Migration or crash-recovery edge cases** in shared-blob mark-and-sweep GC alongside legacy
  per-version `blobs/` snapshots.
