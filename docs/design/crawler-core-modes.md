# Modular Crawler Core Modes (`driver`, `render_wait`, `capture`, `tools`)

> Status: design specification and local implementation slice. Builds directly on
> [pluggable-drivers.md](pluggable-drivers.md), [m2-fetch-isolation.md](m2-fetch-isolation.md),
> and [page-components.md](page-components.md). Follows
> [DR-001](../decisions/DR-001-independent-and-clean-room.md),
> [DR-002](../decisions/DR-002-go-daemon-and-worker-boundary.md),
> [DR-003](../decisions/DR-003-open-source-scope-and-contracts.md), and
> [DR-006](../decisions/DR-006-structural-capture-and-policy-export.md).

## 1. Purpose

TIDED separates four orthogonal choices on every HTTP(S) module so workflows can stay lightweight
when plain HTTP suffices and add deeper instrumentation only where a source demands it:

1. **Driver (`driver`)** — built-in polite HTTP, built-in headless Chrome, or an operator-installed
   external `fetch-worker` driver (for example Playwright, Selenium, or a custom external driver)
   speaking the documented `WorkerRequest` → `WorkerResponse` JSON contract.
2. **JS Settle Timer (`render_wait`)** — bounded wait budget (`0s` to `60s`) forwarded to headless
   Chrome (as the time a loaded page gets) and external drivers (`render_wait_ms`).
3. **Capture Mode (`capture`)** — `snapshot` (default single stored projection), `package` (atomic
   multi-file bundle storing `raw.html`, `components.json`, `links.txt`, optional `redirects.json`,
   optional `screenshot.png`, and a deterministic `index` manifest with typed numeric/categorical
   `features`), or `screenshot` (viewport PNG plus `index` metadata manifest).
4. **Opt-In Tools (`tools`)** — explicit per-module instrumentation (`redirect_trace`, `screenshot`)
   that stays completely off unless declared so routine fetches pay zero extra latency.

## 2. Clean-Room Standards Basis

- HTTP redirect semantics (`3xx`, `Location`, `Set-Cookie` header names): RFC 9110,
  <https://www.rfc-editor.org/rfc/rfc9110#section-15.4>.
- Static HTML `<meta http-equiv="refresh">` parsing: WHATWG HTML Living Standard,
  <https://html.spec.whatwg.org/multipage/semantics.html#attr-meta-http-equiv-refresh>.
- Headless Chromium and its `--window-size` flag: Chromium Headless documentation,
  <https://developer.chrome.com/docs/chromium/headless>. The commands TIDED gives it
  (`Emulation.setVirtualTimePolicy`, `Page.captureScreenshot` and others): Chrome DevTools Protocol,
  <https://chromedevtools.github.io/devtools-protocol/>.

## 3. Security and Trust-Boundary Rules

1. **Checked-in manifests cannot execute arbitrary repository paths.**
   - `driver` accepts either built-in names (`""`, `"http"`, `"chrome"`) or a strict slug matching
     `^[a-z0-9][a-z0-9_-]{0,31}$` (no slashes, whitespace, `..`, or shell metacharacters).
   - External drivers resolve **only** through explicit operator-controlled local paths:
     `TIDED_DRIVER_<UPPER_SLUG>` (with `-` mapped to `_`) first, then `exec.LookPath("tided-driver-" + slug)`.
   - Missing or non-executable external drivers fail closed (`errored: driver <name> not installed`)
     and never fall back to plain HTTP.
   - External drivers execute inside the exact same isolated subprocess sandbox as built-in
     `tided fetch-worker` (stripped environment without `$TIDED_HOME`/`$HOME`, fresh empty temp
     working directory, single JSON `WorkerRequest` on `stdin`, bounded `stdout`/`stderr`, context
     timeout).
2. **Cookie values are never persisted in redirect traces.**
   - `tools = ["redirect_trace"]` records sorted cookie **names** observed in `Set-Cookie` headers
     per hop (`set_cookie_names`) and strips all cookie values and attributes.
3. **Static redirect indicators never execute JavaScript.**
   - `redirect_trace` inspects the retained HTML for `<meta http-equiv="refresh">` directives and
     static JavaScript redirect token patterns (`location.href =`, `location.replace(`,
     `location.assign(`) without evaluating code.
4. **Deterministic, wall-clock-free bundle artifacts.**
   - `package`, `screenshot`, and `redirects.json` JSON documents omit wall-clock timestamps so
     unchanged upstream responses hash identically in TIDED's content-addressed store (zero
     spurious `versions` or `changed_since` churn). Observation times remain in `state.json` and
     the read envelope (`fresh_as_of`, `changed_since`).
5. **Safe default reads on binary-bearing bundles.**
   - For `capture = "package"`, `capture = "screenshot"`, and modules with `tools` attached,
     `store.Latest` returns the JSON `index` manifest rather than concatenating binary PNG bytes
     into text. Individual bundle files (`raw.html`, `components.json`, `links.txt`,
     `redirects.json`, `screenshot.png`) are readable via `tided read <module> -path <path>` and
     MCP `tided_read(module, path)` / `resources/read`, with `screenshot.png` metadata-only under
     `envelope.IsBinary`.

## 4. Artifact Contracts

### 4.1 `tided.redirect-trace/v1` (`redirects.json`)

```json
{
  "schema": "tided.redirect-trace/v1",
  "initial_url": "https://example.org/start",
  "final_url": "https://example.org/landing",
  "hop_count": 2,
  "complete": true,
  "hops": [
    {
      "hop": 1,
      "url": "https://example.org/start",
      "status": 302,
      "mechanism": "http_redirect",
      "location_raw": "/landing",
      "location_resolved": "https://example.org/landing",
      "set_cookie_names": ["session_hint"]
    },
    {
      "hop": 2,
      "url": "https://example.org/landing",
      "status": 200,
      "mechanism": "final_response",
      "content_type": "text/html"
    }
  ],
  "meta_refresh_targets": [],
  "js_redirect_indicators": []
}
```

### 4.2 `tided.capture-package/v1` (`index` in `capture = "package"`)

Stores `raw.html`, `components.json`, optional `links.txt`, optional `redirects.json`, optional
`screenshot.png`, and `index` (JSON manifest):

- `schema`: `"tided.capture-package/v1"`
- `capture`: `"package"`
- `final_url`, `representation` (`"http_html"` | `"rendered_dom"`), `content_type`, `http_status`,
  `render_wait_ms`, `driver`, `tools`
- `artifacts[]`: sorted list of `{path, mime_type, bytes, sha256}` covering every sibling file in
  the bundle
- `features`: flat typed numeric and categorical measurements (`http_status`, `raw_bytes`,
  `redirect_hops`, `meta_refresh_count`, `js_redirect_indicator_count`, `components_emitted`,
  `tables_count`, `media_count`, `controls_count`, `frames_count`, `scripts_count`,
  `coverage_status`, `screenshot_captured`) suitable for downstream deterministic or formulaic
  rule engines without coupling TIDED to any external evaluator

### 4.3 `tided.capture-screenshot/v1` (`index` in `capture = "screenshot"`)

Stores `screenshot.png` (`image/png`) and `index` (`application/json`) containing `schema`,
`capture`, `final_url`, `viewport`, `render_wait_ms`, `driver`, and `screenshot: {path, mime_type,
bytes, sha256}`.

## 5. Manifest & CLI Surface

```toml
[[module]]
name = "global-fares"
source = "https://fares.example.org/routes"
schedule = "15m"
shape = "components"
parsers = ["text", "tables", "media"]
driver = "chrome"               # "" | "http" | "chrome" | external slug
render_wait = "2500ms"          # bounded 0s..60s JS settle timer
capture = "package"             # "snapshot" (default) | "package" | "screenshot"
tools = ["redirect_trace", "screenshot"]
```

## 6. Acceptance Criteria

Verified offline by `hack/acceptance/crawler_core_modes.sh` and `go test -race ./...`:

1. External `driver = "custom"` resolves strictly via `TIDED_DRIVER_CUSTOM` (rejecting unsafe
   driver names and failing closed when uninstalled) and exchanges `WorkerRequest` (`render_wait_ms`,
   `capture`, `tools`, `parsers`) → `WorkerResponse` inside the isolated subprocess sandbox.
2. `render_wait` is the time headless Chrome gives a loaded page (the `budget` of
   `Emulation.setVirtualTimePolicy`) and goes to external drivers as `render_wait_ms`; negative or
   >60s durations are rejected at manifest load.
3. `tools = ["redirect_trace"]` records multi-hop HTTP redirects, strips cookie values (preserving
   only sorted cookie names), detects static `<meta http-equiv="refresh">` and JS redirect
   declarations without executing JS, and stores `redirects.json`.
4. `capture = "package"` atomically stores `index`, `raw.html`, `components.json`, `links.txt`,
   optional `redirects.json`, and optional `screenshot.png`, populates typed `features`, produces
   zero version churn on identical refetch, and serves every path cleanly over CLI and `tided mcp`.
5. `capture = "screenshot"` captures a PNG via fixture/local browser, fails closed with
   `errored: no browser` when absent, serves `index` JSON on `tided read`, and withholds binary PNG
   bytes with exact `sha256` and `bytes` on `tided read -path screenshot.png`.
