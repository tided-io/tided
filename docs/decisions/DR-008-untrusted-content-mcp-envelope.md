# DR-008: Untrusted-content trust envelope for MCP reads

**Date:** 2026-12-19. **Status:** draft (open for collaborator review), and built for the most part
([What is built](#what-is-built)). **Maintainer:** veronaimars.
**Catalyst:** Design proposal 3 (`untrusted-content-envelope.md`) by `@kitsumiko` (PR #8).

## Question

How should `tided mcp` (and optionally `tided read` / `tided_diff`) separate keeper-authored
provenance metadata from third-party source bytes so prompt-injection payloads inside fetched pages
cannot spoof envelope fields or masquerade as trusted instructions, without breaking existing
JSON-parsing consumers?

## Context

- Every byte TIDED serves over MCP (`resources/read`, `tided_read`, `tided_grep`, and upcoming
  `tided_diff`) originates from an untrusted third-party source.
- Today the only defence is a single sentence in the `tided_read` tool description (`internal/mcpserver/server.go`).
  JSON string escaping protects the JSON parser, not a language model reading the decoded tool text:
  fetched content can imitate envelope keys (`"stale": false`, `"refused": ""`) or append fake
  system notices.
- At the same time, existing CLI pipelines, acceptance gates (`hack/acceptance/*.sh`), and downstream
  scripts parse `tided read` stdout directly as a single JSON object. Any framing change needs an
  explicit versioned schema and backward-compatible rollout path.

## Options

1. **Keep plain JSON envelopes and rely solely on tool-description warnings.**
   - *Cost of being wrong:* leaves a known prompt-injection delivery surface unmitigated on the
     primary agent integration plane.
2. **Switch all CLI and MCP reads to framed text immediately with no opt-out.**
   - *Cost of being wrong:* breaks every existing JSON consumer and acceptance test overnight.
3. **Adopt a three-layer MCP defence-in-depth model:**
   - **Layer 1 (for unstructured prose):** Versioned two-block trust envelope (Layout B) with
     collision-safe per-response nonce framing and visible ASCII neutralization with honesty
     counters (`framing = "delimited"` / `"none"`).
   - **Layer 2 (for high-stakes structured data):** Optional constrained-output exposure per module
     (`exposure = "structured"`) serving only deterministically extracted fields, columns, tables,
     or links (`DR-009`) and withholding raw free-form webpage prose over MCP.
   - **Layer 3 (privilege separation):** Keep default `tided mcp` strictly read-only, while keeping
     source discovery on a separate, sandboxed, proposal-only lane.
   - *Cost of being wrong:* low; every layer is additive, deterministic, and cleanly decoupled from
     unaltered stored digests (`sha256`).

## Proposed decision (Option 3)

### Layer 1: Two-block trust envelope and nonce framing (for prose reads)

1. **Separate trusted metadata from untrusted content (Layout B):**
   - MCP tool responses (`tided_read`, `tided_grep`, and future `tided_diff`) return two distinct
     content blocks when `framing = "delimited"`:
     - Block 1: keeper-authored JSON metadata envelope (without raw source `content`), carrying
       `schema`, `uri`, `source`, `sha256`, timestamps (`fresh_as_of`, `source_as_of`,
       `knowable_at`), health, budget fields, `framing: "delimited"`, `delimiter_id`,
       `content_altered`, and `neutralized`.
     - Block 2: fixed plain-text untrusted-data notice followed by the source slice enclosed in a
       per-response random nonce fence:
       `<tided-data id="<nonce>"> ... </tided-data id="<nonce>">`.
   - `resources/read` returns two `ResourceContents` entries (`application/json` metadata plus
     `text/plain` framed content) under `framing = "delimited"` so resource and tool reads share the
     exact same structural separation.
   - If the random nonce collides with slice bytes, redraw until collision-free.
2. **Visible ASCII neutralization (never invisible Unicode, never silent edits):**
   - Lookalike fence tags (`<tided-data`, `</tided-data`) inside source bytes are neutralized using
     explicit visible ASCII escaping (`&lt;tided-data`, `&lt;/tided-data`), never zero-width or
     bidirectional Unicode characters.
   - Every neutralization increments `neutralized` and sets `content_altered: true` in Block 1.
   - `sha256` and `bytes` always remain the exact digest and length of the unaltered stored snapshot.

### Layer 2: Optional constrained-output exposure (`exposure = "structured"`)

- Modules carrying high-stakes structured data (for example financial tables, statutory indices,
  CSVs, or projected JSON endpoints) may set `exposure = "structured"` (alongside a `Reader` / lens
  in [DR-009](DR-009-file-agnostic-readers-and-open-ecosystem.md) or `shape = "components"` /
  `"links"`).
- Under `exposure = "structured"`, `tided mcp` serves only the deterministically extracted
  structured projection (projected columns, JSON keys, tables, or links) and refuses raw prose
  paths (`raw.html`, raw body dumps) over MCP. This reduces the prompt-injection surface before the
  model sees any third-party narrative text.

### Layer 3: Read-only MCP boundary and separate proposal-only discovery

- Default `tided mcp` remains strictly read-only at compile time (`internal/mcpserver` imports only
  `budget`, `envelope`, and `store`, never `fetch`, `discover`, or `search`). An injected webpage
  read through `tided mcp` can never trigger outbound network requests or mutate `tided.toml`.
- Source discovery (`tided discover`) operates on a separate, sandboxed, **proposal-only** lane
  (`discover-worker` subprocess with stripped environment and explicit caps, emitting `-emit-toml`
  proposals without mutating disk config). Operators invoke discovery via CLI or gated agent skills;
  any future opt-in MCP discovery surface must stay separate from default read-only `tided mcp` and
  enforce the same proposal-only, origin-bounded invariant.

### Budget accounting, rollout compatibility, and honest security claim

- Content slicing (`bytes_per_read` / `tokens_per_read`) applies to the source slice itself so
  framing wrapper bytes never shrink a module's usable read ceiling; total estimated tokens are
  reported transparently.
- CLI `tided read` defaults to `framing = "none"` (exact JSON envelope) unless `--framing delimited`
  is requested, preserving all shell pipelines and acceptance scripts.
- MCP tools accept `framing` (`delimited` | `none`), shipping opt-in first and switching MCP
  default to `delimited` once `tided-io/tided-spec` schemas and in-repo harnesses migrate cleanly.
- All docs state plainly that nonce framing, constrained output, and read-only isolation are
  defence-in-depth mitigations against prompt injection, not a cryptographic guarantee against
  model compliance.

## Consequences

- Agents and MCP clients gain structural separation between keeper provenance and third-party text
  across `tided_read`, `tided_grep`, `resources/read`, and future `tided_diff`.
- Existing CLI JSON scripts and `sha256` verification pipelines remain intact.
- Canonical envelope schema publishes to `tided-io/tided-spec/schemas/envelope/`.
- DR-012 applies Layer 1 to the opt-in `tided_fetch` tool: its answer is always delimited,
  whatever `-framing` says for the read tools, and the final URL and candidate feeds a page or its
  server reported travel in a fence of their own.

## What is built

The code followed this draft before its review. What the review changes here is changed there too.

- **Layer 1:** the two blocks for `tided_read`, `tided_grep`, `tided_diff`, `tided_removals` and
  resource reads. `delimited` has been the default of `tided mcp` from the start, without an opt-in
  release before it. Block 1 has neither `knowable_at` nor a health record. The pages of a site stand
  in one fence, parted by `## <path>` lines that a page can imitate.
- **Layer 2:** `exposure = "structured"`, for the shapes `components`, `links` and `json` and for a
  module with a reader.
- **Layer 3:** a test holds the default server to packages that reach neither the network nor another
  program (`internal/mcpserver/imports_test.go`).

[Kept Sources](../user/kept-sources.md#what-an-agent-gets) is the user's side of it.

## Feedback invited (`@kitsumiko` and `@tided-io/open-source-leadership`)

Before DR-008 is locked, we invite feedback on:

- **Missed bypass or edge-case payloads** (for example multi-block MCP client rendering quirks,
  partial UTF-8 boundary slicing around fence tags, or diff-header spoofing in `tided_diff`).
- **Additional MCP client compatibility requirements** across Claude Code, Codex, Cursor, and local
  open-weight agent loops.
