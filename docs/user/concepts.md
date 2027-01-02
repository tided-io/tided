# Core Concepts

## Modules and projects

A **module** pairs one external or local `source` with a `schedule` and a `shape` (`page`, `pages`, `raw`, `links`, `feed`, `json`, `folder`, or `news`). A **project** groups modules in a checked-in `tided.toml` manifest alongside optional `[budget]` ceilings. One keeper daemon serves every project on the machine and deduplicates fetches when two projects declare the same HTTP source.

## Read envelopes and provenance

Every read over CLI (`tided read`) or MCP (`resources/read`, `tided_read`) returns a JSON envelope. Over MCP the text of the source follows in a block of its own ([Kept Sources](kept-sources.md#what-an-agent-gets)). The envelope contains:
- `uri`, `source`, `sha256`, and `content_type` — exact publisher identity and SHA-256 digest of stored bytes
- `fresh_as_of`, `changed_since`, and `stale` — when the source was last verified and when its content last changed
- `source_as_of` with `source_as_of_basis` — the date the source itself gives its content, when it gives one ([Kept Sources](kept-sources.md#three-times))
- `bytes`, `tokens_estimate`, `truncated`, and `refused` — size accounting and budget enforcement

Binary payloads (such as PDFs, archives, or images) set `"binary": true`, return an empty `"content"`, set `"tokens_estimate": 0`, and preserve the exact `sha256`, `bytes`, `source`, and `content_type`.

Text is stored in UTF-8. A page, feed or file in an older encoding, such as windows-1252, Shift_JIS or GBK, is converted when it is fetched. `shape = "raw"` keeps the bytes as they came, so a document that is not UTF-8 reads as binary there.

## Version retention

Each changed fetch stores a complete new version of the module. `keep_versions` (per module in `tided.toml`, default `50`, minimum `1`) bounds how many stored versions are kept: after every successful stored fetch (changed or unchanged, excluding HTTP `304 Not Modified` polls), the keeper removes the oldest versions beyond the limit and never the latest. A removed version is first moved aside under a hidden name, so a concurrent read never sees a half-deleted version. Lowering `keep_versions` trims an existing store on the module's next stored fetch. The `versions` count in `tided status` and `tided_list` counts versions written since the module was added, so it can exceed `keep_versions`. `shape = "news"` does not accept `keep_versions`: it keeps its own two complete snapshots, with article revisions bounded inside each one.

## Budgets (R-14, R-15)

Projects configure four optional ceilings under `[budget]` in `tided.toml`:
- `bytes_per_fetch` (default `8MB`) — rejected during fetch if upstream exceeds the ceiling
- `bytes_per_read` (default `256KB`) and `tokens_per_read` (default `8000`) — slice each read deterministically
- `tokens_per_day` (default `400000`) — tracked per harness per UTC day; once exceeded, both `tided_read` and `tided_grep` return a normal envelope with `"content": ""`, `"truncated": true`, and `"refused": "tokens_per_day"` instead of an MCP error

## Fetch isolation and politeness (R-17..R-21)

Standard HTTP and rendered module fetches (`page`, `pages`, `raw`, `feed`, `json`, `links`) run inside an isolated `tided fetch-worker` child process with a stripped environment (no `$TIDED_HOME` or `$HOME`) and a fresh temporary working directory. A parser crash, browser crash, or oversized output kills only the worker and leaves the keeper daemon and stored snapshots untouched. `shape = "news"` and the network reads of `upkeep` run in children of their own (`tided news-worker`, `tided upkeep-worker`).

Per-module controls in `tided.toml`:
- `shape = "pages"` — walks same-origin links under the resolved seed path prefix up to `max_pages` (default `100`), filtered by optional `include` and `exclude` regexes both before queuing and after same-origin redirects
- A page that sends its reader on at once (`<meta http-equiv="refresh">` with a delay of zero, to another page) is followed like a redirect, under the same hop limit, `robots.txt` check and target rules; `shape = "raw"`, `"json"` and `"feed"`, `capture = "package"` and `tools = ["redirect_trace"]` keep what the address returned
- `host_interval` and `max_concurrent` — enforce minimum per-origin spacing and concurrency inside the worker alongside `robots.txt` and User-Agent `TIDED/0.1 (+https://tided.io/bot)`
- `render = true` — opens the page in a local headless Chrome/Chromium (override the binary with `$TIDED_BROWSER`, or set `TIDED_BROWSER=none` to disable); fails closed with `errored: no browser` when absent and never downgrades silently to plain HTTP
- `driver = "playwright"` (or `"browser"`, `"cdp"`, another installed driver) — reads the page with that browser every time and makes no plain fetch first. For one page the same is `tided fetch <url> -driver playwright`, and for every page an agent asks for it is `tided agent install claude -fetch -fetch-driver playwright`
- HTML5 boilerplate (`<!-- ... -->`, `script`, `style`, `nav`, `footer`, `svg`, `noscript`, `template`, `head`) is stripped before content hashing so chrome-only edits create zero new versions. So is a sidebar: an `aside` outside `main`, or outside every `article` on a page without `main`. On a page with neither, an `aside` is stripped when it is little more than a list of links, or when the rest of the page is still a script's empty shell. A note or a footnote written as `aside` in the text is kept. What the page marks `hidden` is stripped when the page holds no script and no link that could show it
