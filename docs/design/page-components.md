# Structural Page-Component Extraction (`shape = "components"`, `tided parse`)

> Status: design specification and M2.5 implementation slice (`tided.page-components/v1`).
> Follows [DR-001](../decisions/DR-001-independent-and-clean-room.md) (independent clean-room
> engineering from public web standards), [DR-002](../decisions/DR-002-go-daemon-and-worker-boundary.md)
> (`CGO_ENABLED=0` static Go binary), [DR-003](../decisions/DR-003-open-source-scope-and-contracts.md)
> (open structural substrate; domain classifiers and custom extractors remain downstream), and
> [DR-006](../decisions/DR-006-structural-capture-and-policy-export.md) (structural capture and
> decoupled policy export).

## 1. Problem and Goal

`shape = "page"` strips HTML to flat visible text and drops `<script>`, `<style>`, `<nav>`,
`<footer>`, `<noscript>`, and `<template>` subtrees, and an `<aside>` beside the main part of the
page (`internal/fetch/fetch.go`). That works well for boilerplate-resilient text change detection,
but loses document structure needed by richer local workflows:

- Structured documentation and API changelog monitoring (sections, headings, code blocks, tables).
- Catalog, fare, or price tables where values are split across inline markup (`<span>`, `<b>`).
- Editorial and magazine references (headings, article sections, `<figure>` captions, resolved
  image URLs).
- Structured page analysis that needs observed forms, form-less controls, child frame declarations,
  inline data blocks, and script inventories without flattening markup or trusting author attributes.

This subsystem adds a deterministic, bounded HTML5 structural extractor (`internal/pagecomp`),
exposed in two ways:

1. **`shape = "components"`** inside `tided.toml`, `tided add`, `tided fetch`, `tided sync`,
   `tided fetch-worker`, `tided read`, `tided grep`, and `tided mcp`.
2. **`tided parse`** — a pure offline, zero-daemon, zero-network CLI command that extracts
   `tided.page-components/v1` JSON (or JSONL) directly from saved HTML bytes on disk or `stdin`.

## 2. Clean-Room Standards Basis

All parsing rules derive from public specifications (verified against specification URLs):

- HTML5 tree construction, implicit elements, foster parenting, inert `<template>`/`<noscript>`,
  form association, and `<base href>`: WHATWG HTML Living Standard,
  <https://html.spec.whatwg.org/multipage/parsing.html> and
  <https://html.spec.whatwg.org/multipage/form-control-infrastructure.html>.
- Observed ARIA landmark and labeling attributes (`role`, `aria-label`, `aria-labelledby`,
  `aria-hidden`): W3C WAI-ARIA 1.2, <https://www.w3.org/TR/wai-aria-1.2/>.
- Relative URL resolution: RFC 3986, <https://www.rfc-editor.org/rfc/rfc3986>.
- Parser implementation: `golang.org/x/net/html` (already a direct dependency in `go.mod`, pure Go,
  `CGO_ENABLED=0`).

## 3. Core Invariants

1. **Observed structure only, never verdicts or trusted roles.** Observed HTML tags and ARIA
   attributes (`<main>`, `<aside>`, `role="complementary"`, `hidden`, `inert`) are preserved as
   untrusted document declarations. TIDED never treats an author-supplied tag or role as verified
   purpose, visibility, brand ownership, or safety.
2. **Preserve hidden and inert regions explicitly.** `<template>`, `<noscript>`, `inert`,
   `hidden`, `aria-hidden="true"`, `<nav>`, `<aside>`, and `<footer>` subtrees are retained with
   explicit `inert` and `hidden_declared` booleans rather than silently discarded.
3. **Honest half-open source spans (`[byte_start, byte_end)`).**
   - Every span refers strictly to the exact retained input bytes (`input.sha256`, `input.bytes`).
   - A two-pass scanner runs `html.NewTokenizer` over the raw bytes to record exact token slices and
     SHA-256 digests, then aligns `html.Parse` tree nodes against those tokens:
     - `exact_token`: unique matching raw token in the document.
     - `multiple_possible_tokens`: more than one identical raw token exists; the next monotonic
       occurrence is recorded with `candidate_count` set so ambiguity stays explicit.
     - `enclosing_fallback`: parser-inferred or tree-repaired node (`inferred: true`, such as
       implicit `<html>`/`<head>`/`<body>`/`<tbody>` or adoption-agency splits); references the
       nearest explicit ancestor span when available, or omits span (`none`) at document root.
   - Normalized text runs never fabricate character-level word offsets; each contributing text run
     keeps the span of its underlying raw text token.
4. **Inline phrase recovery without cross-region merging.** Text inside inline phrasing tags
   (`<span>`, `<b>`, `<strong>`, `<em>`, `<code>`, `<mark>`, `<small>`, etc.) is combined in order
   on its owning structural component (heading, paragraph, list item, table cell, link, label,
   button) without merging across sibling structural regions, scripts, styles, comments, or
   attributes.
5. **Controls independent of `<form>` with mandatory value redaction.**
   - `<input>`, `<textarea>`, `<select>`, and `<button>` elements are indexed whether inside a
     `<form>`, linked by the HTML `form` attribute, or completely form-less
     (`form_association: "none"`).
   - Attribute retention uses a strict allowlist. Entered/default control values (`value` on
     `<input>`/`<option>`, text inside `<textarea>`) are never emitted into `attrs` or `controls`;
     instead `value_redacted: true` records that a value was present.
6. **Frames, scripts, and data blocks stay distinct.**
   - `<iframe>` and `<frame>` elements record `content_coverage: "unavailable_static_html"` when
     parsing a single HTML representation so top-frame counts never masquerade as page-wide absence.
   - `<script>` elements separate `inline` vs. external `src`, `kind: "data_block"` (e.g.,
     `application/json`, `application/ld+json`, `importmap`, `speculationrules`) vs.
     `kind: "javascript"`, preserve repeated script occurrences even when `body_sha256` matches,
     and never execute script code or fetch external URLs.
   - An optional bounded static lexical scanner (`StaticScriptSyntax`) extracts static `import` /
     `export ... from` specifiers, `import(...)` string literals, literal `http(s)://` URLs, and
     identifier call names while marking unresolved computed expressions (`has_computed_refs: true`)
     and never conflating static string literals with runtime execution or data flow.
7. **Strict budgets, fail-closed coverage, and honest zeroes.**
   - Bounds apply to input bytes, tokens, DOM nodes, tree depth, emitted components, text bytes,
     relationships, table cells, and script inspection bytes, with cooperative `context.Context`
     cancellation checks.
   - Context cancellation returns an error rather than a partial or empty success.
   - Exceeding any structural budget sets `coverage.status = "partial"`, names every exhausted cap
     in `coverage.limits_reached`, and records reasons in `coverage.reasons`.
   - Non-HTML `Content-Type` inputs (for example `application/json`, `application/javascript`, or
     `text/plain`) set `coverage.status = "unsupported"` and `coverage.html_tree = "unsupported"`
     without fabricating HTML components or zero-control claims.
8. **Deterministic, wall-clock-free canonical output.**
   - `tided.page-components/v1` omits wall-clock timestamps inside the structural JSON itself so
     identical `(bytes, representation, document_url, options)` produce byte-identical JSON and a
     stable SHA-256 in TIDED's content-addressed store (`fresh_as_of` and `changed_since` remain
     owned by TIDED's state and read envelope).
   - Context-sensitive fields (resolved URLs) depend on `document_url` and `<base href>`. An
     in-process bounded cache keys entries by `(input_sha256, representation, document_url,
     content_type, charset, options_digest)` so identical bytes at different URLs never share
     resolved targets.
   - A page that is not UTF-8 is converted before it is parsed. `input.charset` then names the
     encoding it was converted from, and `bytes`, `sha256` and every span are those of the page in
     UTF-8. Without the field they are those of the bytes as they came.

## 4. Schema Summary (`tided.page-components/v1`)

Top-level JSON object:

| Field | Semantics |
|---|---|
| `schema` | Literal `"tided.page-components/v1"`. |
| `extractor` | Extractor name, version, parser identifier, budget profile, and effective options. |
| `input` | `document_url`, `effective_base_url`, `representation` (`http_html`, `rendered_dom`, `raw_html`), `content_type`, `charset` (only for a converted page), exact `bytes`, and `sha256`. |
| `coverage` | Overall `status` (`complete`, `partial`, `unsupported`), per-module states (`html_tree`, `text_runs`, `controls`, `links`, `media`, `scripts`, `script_syntax`, `frames`), `limits_reached`, `reasons`, and parse `stats`. |
| `components` | Ordered structural nodes with document-local `id` (`c0`, `c1`, ...), `parent_id`, `order`, `kind`, `tag`, `inert`, `hidden_declared`, `inferred`, `repair_reason`, allowlisted `attrs`, bounded `text`, `text_runs`, and `span`. |
| `relationships` | Explicit `label_for_control`, `form_owns_control`, and `resource_ref` edges with `basis` and `ambiguous` flags. |
| `controls` | Independent control index (`component_id`, `form_id`, `form_association`, `tag`, `type`, `name`, `id`, `autocomplete`, `disabled`, `hidden_declared`, `inert`, `label_ids`, `label_text`, `value_redacted`). |
| `frames` | Declared `<iframe>`/`<frame>` entries with resolved `src` and explicit `content_coverage`. |
| `scripts` | Inline and external `<script>` index with `kind`, `declared_type`, `body_bytes`, `body_sha256`, `json_valid`, and optional `static_syntax`. |
| `tables` | Structured `<table>` summaries (`caption`, `headers`, `rows`, `truncated`) linked to their `component_id`. |
| `media` | Structured `<img>`/`<source>`/`<video>`/`<audio>` entries (`src_raw`, `src_resolved`, `alt`, `caption`, `hidden_declared`, `inert`). |

## 5. Worker and CLI Integration

- `tided.toml` and `tided add` accept `shape = "components"` on HTTP(S) modules, with optional
  `parsers = ["text", "links", "controls", "frames", "scripts", "script_syntax", "tables", "media"]`
  to select only the structural projections needed (unselected modules explicitly report
  `not_requested`), alongside `render = true` (which sets `representation = "rendered_dom"`,
  whereas plain HTTP sets `representation = "http_html"`).
- `tided fetch-worker` runs extraction inside the existing isolated subprocess boundary (R-17),
  emitting canonical indented JSON (`application/json`) so `tided read`, `tided grep`, and
  `tided mcp` serve bounded slices with freshness envelopes attached.
- `tided parse [-url URL] [-representation http_html|rendered_dom|raw_html] [-content-type text/html] [-only LIST] [-no-script-syntax] [-jsonl] [FILE...]`
  runs the same `internal/pagecomp` extractor offline without starting a daemon or making network
  requests.

## 6. Acceptance Criteria

Verified offline by `hack/acceptance/page_components.sh` and `go test -race ./internal/pagecomp/...`:

1. Hierarchical structure, headings, tables, media + captions, and links retain parent IDs,
   reading order, and exact byte spans verified against raw input slices.
2. Phrases split across inline markup recover ordered `text_runs` without merging adjacent
   `<aside>`/`<footer>` regions.
3. Hidden/inert regions (`<template>`, `<noscript>`, `hidden`, `<aside>`) stay inspectable with
   explicit flags and never suppress underlying controls or scripts.
4. Form-less, disabled, hidden, and password controls are indexed independently with values
   strictly redacted (`value_redacted: true`, raw password value absent from output).
5. Declared `<iframe>` elements carry `content_coverage: "unavailable_static_html"`.
6. Malformed HTML, implicit `<tbody>`, adoption-agency repairs, and duplicate identical tokens
   produce honest `inferred: true` / `multiple_possible_tokens` / `enclosing_fallback` spans
   without fabricated exact offsets.
7. Inline scripts, JSON data blocks, external script declarations, repeated identical scripts, and
   non-HTML responses (`application/json`, `application/javascript`) retain distinct
   representations; static JS syntax never executes code and flags computed references explicitly.
8. Budget exhaustion produces `coverage.status = "partial"` with named `limits_reached`; context
   cancellation returns an error.
9. Identical HTML fetched twice through `shape = "components"` (including via HTTP 304 and forced
   re-fetch) stores one stable SHA-256 with zero version churn; changing content increments versions
   and updates `changed_since`; `tided mcp` serves bounded JSON reads.
