# Pluggable Fetch Drivers (`tided fetch-worker`)

> Status: M2 wire contract and manifest-selected external `driver = "..."`, `render_wait`, `capture`, and `tools` implemented (`internal/fetch/worker.go`, `internal/fetch/driver.go`, `cmd/tided/worker.go`; see [crawler-core-modes.md](crawler-core-modes.md)).

## Purpose

TIDED separates **knowledge keeping** (scheduling, content-addressed versioning, deduplication,
budget enforcement, and bounded MCP reads) from **acquisition** (HTTP requests, HTML parsing, and
browser rendering). Every standard HTTP and rendered fetch crosses an explicit subprocess boundary
(`tided fetch-worker`) so:

1. A hostile page, parser panic, or browser crash kills only the short-lived worker process and
   cannot corrupt the keeper daemon or stored snapshots (R-17).
2. Community contributors and teams can swap in modular open drivers (built-in Go HTTP, headless
   Chrome, Playwright, or Selenium) with custom timing, concurrency, and politeness settings without
   forking the keeper daemon.
3. Custom or external acquisition engines plug into the exact same open wire contract with
   zero proprietary code compiled into `tided-io/tided` (`docs/decisions/DR-003-open-source-scope-and-contracts.md`).

## Subprocess Isolation Guarantees

When the keeper spawns a fetch worker (`internal/fetch/worker.go`):

- **Command:** `<worker-bin> fetch-worker` (defaults to the `tided` binary itself; for an external
  `driver = "<slug>"`, resolved fail-closed via `$TIDED_DRIVER_<UPPER_SLUG>` or
  `tided-driver-<slug>` on `PATH`; otherwise overridable via `$TIDED_WORKER_BIN` for testing, in
  which case the keeper gates the replacement like an external driver).
- **Working directory:** fresh empty temporary directory (`os.MkdirTemp`), removed on exit.
- **Environment:** minimal allowlist (`PATH`, `TMPDIR`, `TEMP`, `TMP`, `SYSTEMROOT`, `WINDIR`,
  `SSL_CERT_FILE`, `SSL_CERT_DIR`, proxy variables, `TIDED_BROWSER`, and the operator's
  `TIDED_ROBOTS_OPT_OUT` host list). `$TIDED_HOME`, `$HOME`, store paths, and other modules'
  configuration are withheld.
- **Keeper gate (external drivers and replaced workers):** before the process starts, the keeper
  parses the source, validates its host, resolves the `robots.txt` verdict in a child of its own
  executable, and takes the per-origin pacing slot (DR-011). A disallowed source returns
  `disallowed by robots.txt`, a source the keeper cannot parse returns
  `external driver source refused`, and in both cases the driver is not started.
- **The source a driver receives:** `source` is the URL the keeper checked, in normalised form:
  scheme and host in lower case, dot segments removed, escapes of unreserved characters decoded.
  It is always an absolute `http` or `https` URL with a host name and no embedded credentials.
- **Resource bounds:** `stdin` carries one JSON request; `stdout` is capped to prevent unbounded
  memory growth (oversized output cancels the child context and closes the pipe before `Wait`);
  `stderr` is capped at 4 KiB.

## Wire Contract (`WorkerRequest` → `WorkerResponse`)

### Request (`stdin`, single JSON object)

Example single-document HTTP request (for `shape = "pages"`, `max_pages` / `include` / `exclude`
apply while `capture` stays `"snapshot"`, `tools` is omitted, and conditional `etag` /
`last_modified` validators are never sent; external drivers and rendered fetches likewise omit
single-document HTTP validators):

```json
{
  "source": "https://example.org/docs/index.html",
  "shape": "page",
  "max_bytes": 8388608,
  "host_interval_ms": 250,
  "max_concurrent": 1,
  "parsers": ["text", "tables", "media"],
  "driver": "",
  "render_wait_ms": 0,
  "capture": "package",
  "tools": ["redirect_trace"],
  "render": false,
  "browser_path": "",
  "etag": "\"v1\"",
  "last_modified": "Mon, 30 Nov 2026 08:00:00 GMT"
}
```

### Response (`stdout`, single JSON object)

```json
{
  "files": [
    {
      "path": "index",
      "content": "<base64-encoded bytes>",
      "mime_type": "text/plain"
    }
  ],
  "final_url": "https://example.org/docs/index.html",
  "content_type": "text/plain",
  "title": "Reference",
  "raw_bytes": 14208,
  "not_modified": false,
  "etag": "\"v1\"",
  "last_modified": "Mon, 30 Nov 2026 08:00:00 GMT",
  "outcome": "fetched",
  "status": 200,
  "error": ""
}
```

- A process ends with exit status `0` once it has written its answer, also when the answer is a
  failure. The output of a process that ends with another status is not read: it gave no answer,
  and neither did one whose output is no JSON object. Both are `failed_retryable`.
- `render_wait_ms` is the wait for the page, and is left out when there is none: nobody named one, or
  it is `0s`. Many a page is written by its scripts after it has loaded, so a driver that reads one in
  a browser has a wait of its own for that case. The fallback driver of a kept module gets `2000` when
  the module names no wait, unless it is `browser`.
- A driver has 90 s (3 minutes for `shape = "pages"`), and `render_wait_ms` on top. When that time is
  over, or the fetch is cancelled, the keeper sends `SIGTERM` to the driver's process group and kills
  what is left of the group 3 s later. On Windows the driver is killed at once. A browser that a
  driver started in another process group gets neither signal, so the driver has to end it when it is
  asked to stop.
- `outcome`, `status`, `reason`, `retry_after_s` and `signals` say what happened as data
  ([typed-fetch-results.md](typed-fetch-results.md)). `outcome` is one of `fetched`, `unchanged`,
  `incomplete`, `failed_retryable`, `failed_permanent`, `failed_config`; `status` is the HTTP status
  of the final response; `reason` is one value from the closed list in that document. All five are
  optional for an external driver. A driver that reports a failure should send `status` when it
  saw one: the keeper then classifies the failure exactly (a `404` is `not_found` and is never
  retried along `fallback_drivers`). A failure with error text alone is read as
  `failed_retryable` / `unclassified`.
- `title` is what an HTML page calls itself, and is optional. The keeper puts it on one line and cuts
  it at 300 characters. A driver that sends none leaves it empty; it is never a reason to fail.
- `robots_policy`, `robots` and `crawl_delay_ms` are keeper facts. The keeper replaces whatever a
  driver put in them.
- `robots_policy` is set by the keeper, never by a driver: `"operator_opt_out"` when the operator's
  `TIDED_ROBOTS_OPT_OUT` list skipped the `robots.txt` check for this fetch, omitted otherwise. It is
  stored on the version the fetch produced and reported by every read of that version.
- A request with `"precheck": true` is answered only by the keeper's own executable: it returns
  the `robots.txt` verdict for `source` in `robots` and fetches nothing. External drivers never
  receive one, and no setting sends one to another binary.
- When `error` is non-empty (for example `errored: no browser` or `disallowed by robots.txt`), the
  keeper records the attempt in `state.json`, marks the module `stale: true`, preserves any
  previous good snapshot untouched, and returns the error without crashing sibling modules.
- Conditional validators (`etag`, `last_modified`) are sent and captured strictly on the initial
  request (`hop == 0`), never on redirected hops (`hop > 0`) or `robots.txt` fetches. When
  `not_modified` is `true` (HTTP `304 Not Modified` against a validator the keeper actually sent),
  the keeper refreshes `fresh_as_of`, clears prior errors and staleness, updates any returned
  validators, and leaves `versions`, `changed_since`, and stored blobs untouched. If a worker
  returns `not_modified: true` when no validator was sent, `RunWorker` fails closed. If no stored
  baseline exists on disk (`versions/` missing), `TouchNotModified` clears stale validators and
  fails closed so the next poll self-heals via an unconditional GET.
- When `files` is returned, the keeper hashes every file, persists any returned `etag` /
  `last_modified` validators, writes a new version directory only if at least one path or SHA-256
  digest changed, and updates `fresh_as_of` / `changed_since`.

## Standard Open Drivers vs. External Drivers

| Driver | Built into `tided`? | Typical use |
|---|---|---|
| **Built-in HTTP (`net/http`)** | Yes (default) | Static docs, feeds, JSON APIs, raw PDFs/archives, hyperlink discovery indexes (`links`), prefix walks (`pages`) |
| **Built-in Headless Chrome** | Yes (`render = true`, uses local Chrome/Chromium) | Single-pass client-rendered pages with zero CGO/dependency overhead |
| **External Playwright / Selenium wrapper** | External open binary speaking `fetch-worker` JSON | Custom browser waits, multi-step scripted navigation, standard Playwright/Selenium grids |
| **Custom external drivers** | Separate repository speaking `fetch-worker` JSON | Domain-specific crawling, custom authentication, or specialized extraction returning structured entries inside `files[]` |

## Contract Invariants for Any Custom Driver

1. Enforce `max_bytes` before returning data. The keeper checks `robots.txt` for the dispatched
   URL and paces dispatches per origin before the driver starts
   ([DR-011](../decisions/DR-011-keeper-driver-gate-and-robots-opt-out.md),
   [driver-gate-and-robots-opt-out.md](driver-gate-and-robots-opt-out.md)), so a driver is never
   started for a URL `robots.txt` disallows. The keeper sees that one URL. Every other request is
   the driver's to check: a driver that requests more than the dispatched URL (the pages of a
   `shape = "pages"` walk, a discovery crawl beyond its seeds, a redirect it follows) must enforce
   `robots.txt`, `host_interval_ms` and `max_concurrent` for each of those requests itself.
2. Never access `$TIDED_HOME` or assume store layout; return all fetched payloads strictly on `stdout`.
3. Fail closed on missing dependencies (e.g., `errored: no browser`), policy refusals, or oversized
   responses — never return partial or silently downgraded payloads as success. Report a refusal
   as the site stated it (`error` plus `status`); the keeper decides what happens next.
4. Send the keeper's user agent, `TIDED/0.1 (+https://tided.io/bot)`, on every request to a site. The
   keeper read `robots.txt` as that client before the driver started, so a site sees one client
   on every path and its refusal of that client is the answer.
