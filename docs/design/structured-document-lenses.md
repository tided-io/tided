# Structured and Document Sources as Lenses (PDF, CSV, JSON Selection)

> Status: built, as readers ([DR-009](../decisions/DR-009-file-agnostic-readers-and-open-ecosystem.md)).
> Proposed by `@kitsumiko` in #8 on 2026-12-19; the sections below are the proposal as it was written,
> and their "today" is that day.
>
> - **Built:** `csv` and `json-select` in the keeper (`internal/reader`), and every other format by an
>   external program, as in option C: `pdf`, `docx` and `xlsx` are in
>   [`tided-plugins`](https://github.com/tided-io/tided-plugins). The text is stored as `index`, the
>   file as `raw` with `keep_raw`, and a reader that fails leaves the version before in place.
>   [Kept Sources](../user/kept-sources.md#csv-json-and-documents) explains it to a user.
> - **Built differently:** the key is `reader`, with its settings under `[module.reader_options]`. A
>   table stays CSV, sorted by one column. `json-select` takes dotted names with `[]` for a list and
>   gives one indented JSON object, with `null` for what is missing. `keep_raw` is off unless it is
>   set, and with it every change of the file makes a version. A table over `max_rows`, 10,000 unless
>   it is set, is cut, and a read does not say so; § 3.3 asks for a refusal.
> - **Not built:** a guess at the delimiter, the `meta` path, and `lens_status`, `raw_available` and
>   `raw_sha256` in the envelope.
>
> Extends the shaping stage of the fetch worker (`ShapeWithContext`, `internal/fetch/fetch.go`) and the
> manifest in DESIGN.md §6.1. Builds on [pluggable-drivers.md](pluggable-drivers.md) (the external
> driver seam), [crawler-core-modes.md](crawler-core-modes.md) (`capture = "package"`) and
> [page-components.md](page-components.md). Follows
> [DR-001](../decisions/DR-001-independent-and-clean-room.md),
> [DR-002](../decisions/DR-002-go-daemon-and-worker-boundary.md) (`CGO_ENABLED=0`, isolated
> subprocesses) and [DR-003](../decisions/DR-003-open-source-scope-and-contracts.md).

## 1. Problem

A large share of useful public data is not HTML. Reports and notices are PDFs, statistical releases are
CSV, and many sources expose JSON with hundreds of fields of which a consumer cares about three.

What TIDED does today with each:

- **PDF.** `envelope.IsBinary` (`internal/envelope/envelope.go`) classifies `application/pdf` and any
  body starting `%PDF-` as binary. `BuildWithMeta` then returns the digest, byte count, source and MIME
  type with `content: ""` and `tokens_estimate: 0`. `tided_grep` prints
  `(binary content: ... grep skipped)`. The keeper can detect that a PDF changed (a new `sha256`) and
  can say nothing about what it says. The default `exclude = ["\\.pdf$"]` in DESIGN.md §6.1 shows the
  crawler is steered away from PDFs for the same reason.
- **CSV.** The shaping stage has no CSV case; a `raw` module stores the bytes and serves them as text.
  A large CSV is cut at `bytes_per_read` mid-row, and a re-sorted or re-ordered export changes the
  hash without changing the data.
- **JSON.** `shape = "json"` runs `json.Indent` only ("so that a line is a key: grep finds one value").
  There is no field selection, so unrelated churn (timestamps, request ids, ads) creates versions, and
  the consumer pays tokens for every field.

Use cases: a research agent consuming published reports distributed as PDF; an agent watching many small
municipal notice pages that attach agendas as PDF; back-testing over published statistical tables in CSV;
an agent that wants three fields from a verbose JSON API and a new version only when those three change.

## 2. Goals and non-goals

Goals:

- A `lens` stage that turns a fetched body into deterministic, greppable, bounded text, stored as the
  module's readable path while the original bytes remain available.
- Three lenses: `pdf-text`, `csv` and `json-select`.
- No CGO and no host dependency by default (R-26). Hostile input must be contained (R-17).
- Change detection on the lens output, so irrelevant churn does not create versions (R-21's spirit).
- Honest failure: a document with no extractable text says so; it is never stored as an empty success.

Non-goals:

- No OCR and no layout reconstruction for scanned PDFs. The lens reports `no_text_layer`.
- No spreadsheets (`.xlsx`) or word-processor formats in this proposal.
- No table understanding in PDFs. Tables become text lines in reading order as the PDF stores them.
- No arbitrary query language over JSON (no filters, recursion, expressions).
- No summarisation, entity extraction or classification (DR-003).

## 3. Proposed shape

### 3.1 The lens model

A lens is a pure function `bytes -> (text, metadata)` applied inside the worker after the body is
fetched, in the same slot as the existing shape switch in `ShapeWithContext`. It composes with
`shape = "raw"` or `"json"` (and with `page` bodies served as `application/pdf`).

Manifest keys (all optional):

```toml
[[module]]
name = "agenda"
source = "https://example.org/meetings/agenda.pdf"
shape = "raw"
lens = "pdf-text"
lens_max_pages = 200          # hard ceiling, default 200
keep_raw = true               # store the original bytes as path "raw" (default true)

[[module]]
name = "stats"
source = "https://example.org/data/series.csv"
shape = "raw"
lens = "csv"
csv_columns = ["date", "region", "value"]   # names; default all
csv_key = ["date", "region"]                # sort rows by these for stable diffs
csv_max_rows = 50000

[[module]]
name = "status-api"
source = "https://example.org/api/status.json"
shape = "json"
lens = "json-select"
select = ["$.items[*].id", "$.items[*].title", "$.updated"]
```

The stored version holds `index` (lens text, MIME `text/plain`, or `text/tab-separated-values` and
`application/x-ndjson` for the CSV and JSON lenses) and, if `keep_raw`, `raw` (original bytes, original
MIME). A module with a lens is treated like the package/screenshot case in `store.Latest`: reads default
to `index` rather than a joined multi-path listing, so existing multi-path joining is not triggered.
Change detection uses only `index`; a new `raw` digest with identical `index` stores no new version
(`raw` is refreshed in place only when the lens output changes). A lens failure is an outcome
(`failed_config` or `failed_permanent` per
[fetch-outcomes-source-health.md](fetch-outcomes-source-health.md)) and never replaces a good version.

### 3.2 `pdf-text`

Output: UTF-8 text, pages separated by a line `--- page N ---`, line breaks as the content stream
yields them, whitespace normalised, ligature and soft-hyphen cleanup, no headers or footers removed.
Metadata (title, page count, PDF info dictionary dates) goes in a small `meta` path only when present;
an information-dictionary modification date is a candidate `source_as_of` with basis `pdf-info`
([time-fields.md](time-fields.md)). Encrypted PDFs, PDFs over `lens_max_pages`, or PDFs with no extractable
text yield an explicit failure with reason `encrypted`, `too_many_pages` or `no_text_layer`.

Hostile input: PDF parsers are a classic attack surface. The lens runs only inside `tided fetch-worker`
(already a subprocess with a temp working directory, minimal environment and capped output, per
pluggable-drivers.md), so a parser panic or runaway loop kills the worker and nothing else. Add a CPU
and memory ceiling on the lens stage and a page cap.

Dependency options:

| Option | Shape | Pros | Cons |
|---|---|---|---|
| A. Small in-tree extractor | Write a text-only extractor over `compress/flate`, ASCII85 and the content-stream text operators (`Tj`, `TJ`, `Tf`, `ToUnicode` CMaps) | zero dependency; fully ours; smallest attack surface for a text-only goal | real engineering: font encodings, CID fonts, xref streams and object streams; long tail of malformed files |
| B. Pure-Go library | Vendor a permissively licensed pure-Go PDF reader (candidates to be evaluated, not assumed: the rsc/pdf lineage, `pdfcpu` for structure, others) | faster to ship; a maintained long tail | new dependency in a project that keeps its dependency list short; licence and `CGO_ENABLED=0` must be verified per candidate; text extraction quality varies; maintenance risk |
| C. External driver | A `tided-driver-pdf` binary speaking `fetch-worker` JSON, selected by `driver = "pdf"` and resolved by `$TIDED_DRIVER_PDF` or `PATH` (`internal/fetch/driver.go`); the driver may wrap any extractor, including a system tool | no dependency in open core; licence boundary is a process boundary; operators choose quality vs footprint; uses a seam that already exists and is fail-closed | the open core cannot read PDFs out of the box; the driver contract must carry structured file outputs, which it already does (`files[]`) |

Recommendation for discussion: ship C first (a reference driver in `examples/` or a separate repository,
consistent with DR-003), define the `pdf-text` output contract so any driver conforms, and evaluate A
versus B as a later built-in. Open question 1 asks the maintainer to choose.

### 3.3 `csv`

Parser: `encoding/csv` (RFC 4180), with BOM stripping, delimiter sniff limited to comma, tab and
semicolon, declared via `csv_delimiter` when ambiguous. Output is TSV with a header row. `csv_columns`
selects and orders columns by header name (unknown name fails closed). `csv_key` sorts rows
deterministically so source re-ordering is not a change; without it, source order is kept. Cells are
trimmed of surrounding whitespace, embedded tabs and newlines replaced with a space, and numeric text
is not reinterpreted. `csv_max_rows` and the `bytes_per_fetch` ceiling bound size; exceeding either
fails closed rather than truncating, because a truncated table silently misleads. A `meta` path records
the original row and column counts and header digest.

### 3.4 `json-select`

`select` is a list of restricted paths: `$`, `.key`, `["key"]`, `[N]`, `[*]` only. No filters, slices,
recursion or functions, so evaluation is linear and bounded. Output is canonical JSON Lines: one object
per selected leaf or per array element group, keys sorted, numbers kept as written, `path` plus `value`
(`{"path":"$.items[3].id","value":"A-17"}`), so a line is a field and `tided_grep` finds a value. A path
that matches nothing is recorded as a `missing` line rather than silently dropped, and the module
reports `lens_missing` in health when a previously present path vanishes (a schema change must not look
like "no change"). Invalid JSON fails the lens.

### 3.5 MCP and envelope

No tool changes are needed: reads and greps target the lens output. The envelope gains `lens`
(name), `lens_status` (`ok`, `partial`, `failed`), `raw_available` (true when `raw` is stored) and
`raw_sha256`, so a consumer can verify against original bytes. `tided_read` with `path = "raw"` returns
the binary metadata envelope as today. Because lens text is source-controlled, it is framed per
[untrusted-content-envelope.md](untrusted-content-envelope.md).

## 4. Compatibility and migration

- All keys are optional and additive. A module without `lens` behaves exactly as now, including binary
  PDF handling in `envelope.IsBinary`.
- Existing PDF modules that stored raw bytes under `index` keep working. Adding `lens = "pdf-text"` moves
  the readable text to `index` and raw bytes to `raw` for the next version; the first lens version appears
  as a normal change. `tided_read` of old versions is unaffected (see
  [version-history-and-removals.md](version-history-and-removals.md)).
- Manifest validation: unknown `lens` values fail at `Apply`; today unknown keys outside news are not
  rejected (`internal/manifest/manifest.go`), so lens-related typos need explicit validation.
- Worker wire contract: lens configuration travels in `WorkerRequest` as additive `lens` and options;
  external drivers ignore what they do not know. A built-in worker asked for a lens it lacks fails
  closed.
- No new required dependency in options A and C; option B adds one, which affects DR-002's build matrix
  (`darwin/arm64`, `linux/amd64`, `windows/amd64`).

## 5. Test plan

- PDF: fixtures generated at test time or committed small and licence-clean (single page, multi-page,
  compressed streams, object streams, rotated page, `ToUnicode` map, encrypted, empty, image-only, a
  truncated file, a decompression bomb, a malformed xref). Assert deterministic text, page markers,
  the exact failure reasons, and that a hostile file ends the worker with an error while the keeper
  survives (as in the existing worker tests, `cmd/tided/worker_test.go`).
- CSV: quoted fields with commas and newlines, BOM, CRLF, ragged rows, duplicate headers, wrong column
  names, key sorting stability, re-ordered input yields no new version, row cap fails closed.
- JSON: each path form, `[*]` over nested arrays, missing paths, huge input bounded, unsorted keys
  produce identical output, unrelated field churn stores no version, `lens_missing` on schema change.
- Contract: a stub external driver returning lens output passes the same envelope assertions
  (`driver = "pdf"` via `$TIDED_DRIVER_PDF`).
- Envelope and MCP: `lens`, `lens_status`, `raw_available` in golden JSON; `tided_grep` hits lens text.
- Build: `CGO_ENABLED=0` for the three DR-002 targets, plus a binary-size check if option B is chosen.
- An acceptance script alongside `hack/acceptance/crawler_core_modes.sh`; registered in `phases.json` on
  implementation.

## 6. Alternatives considered

- **Always use a system `pdftotext`.** Not portable across the three platforms in R-26, a host
  dependency, and a licence/packaging question. As a driver (option C) it is acceptable because the
  operator opts in.
- **Treat PDFs as pages and run `HTMLToText`.** Not applicable; the bytes are not markup.
- **Convert PDFs to text server-side outside TIDED.** Defeats TIDED's role of keeping evidence next to
  the fetch (`raw` plus `index` plus digest).
- **A general query language for JSON (JSONPath or jq).** Powerful but unbounded and a dependency;
  the restricted path set covers selection, and richer shaping can live in a driver.
- **Silently truncate large CSVs.** Rejected for honesty; a partial table reads as the whole table.
- **A separate `shape` per format.** Considered; `lens` composes with `shape` and the render and capture
  choices and avoids a combinatorial shape list.

## 7. Open questions for the maintainer

1. PDF: option A (own extractor), B (pure-Go library) or C (external driver first)? Is a reference
   driver in this repository consistent with DR-003, or should it live elsewhere?
2. Should `lens` replace `index` for the module (as proposed) or sit beside it as a derived path,
   keeping `index` as raw bytes for strict backward compatibility?
3. Is a page cap of 200 and a CSV row cap of 50000 the right order of magnitude relative to
   `bytes_per_fetch` (8MB default)?
4. For `pdf-text`, should reading order be left as the content stream gives it, or should a basic
   column/line sort be attempted? The latter is more readable and less deterministic across files.
5. Should the lens set be extensible through the driver seam only, or is a registry for modules
   (DESIGN.md M5, M6) the intended route?
6. Does `json-select` need array-aware identity (for example key an array of objects by `id`) so
   re-ordered arrays do not create versions, or is that driver territory?
