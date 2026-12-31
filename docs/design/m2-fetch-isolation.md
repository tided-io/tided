# M2 Design — Fetch Isolation, Politeness, Boilerplate Stripping, and Render Tier

> Status: Implemented (`hack/acceptance/m2.sh`: `M2: met`, host `sh hack/ci.sh` on 2026-12-20). Governs M2 in [docs/PHASES.md](../PHASES.md), implementing `docs/DESIGN.md` §3, §5.2, §5.5, §6.1, §6.5 and requirements R-17 through R-21.

## 1. Process Isolation Boundary (R-17)

Network fetching and HTML/feed/JSON parsing for standard HTTP module shapes (`page`, `pages`, `raw`, `feed`, `json`, `links`) run in a dedicated child process (`tided fetch-worker`) spawned per fetch task rather than inside the keeper daemon's address space. `shape = "news"` and the network reads of `upkeep` run in children of their own (`tided news-worker`, `tided upkeep-worker`).

1. **Wire contract:** The daemon writes a single JSON `WorkerRequest` to the child's `stdin` (source URL, shape, `max_bytes`, `host_interval_ms`, `max_concurrent`, `max_pages`, `include`/`exclude` regexes, `render` flag) and reads a single JSON `WorkerResponse` (`files[]`, `final_url`, `content_type`, `raw_bytes`, `error`) from `stdout`.
2. **Environment isolation:** The child receives a stripped environment containing only minimal runtime variables (`PATH`, `TMPDIR`, `TEMP`, `TMP`, `SYSTEMROOT`, `WINDIR`, `SSL_CERT_FILE`, `SSL_CERT_DIR`, proxy settings, and `TIDED_BROWSER`). `$TIDED_HOME`, `$HOME`, and other modules' store paths are explicitly withheld.
3. **Working directory isolation:** Each worker executes inside a fresh empty temporary directory removed immediately on exit.
4. **Crash and flood containment:** If a hostile or malformed page panics, kills, stalls, or floods stdout/stderr, only the worker terminates (oversized stdout cancels the child context before `Wait` to avoid pipe deadlocks; `stderr` is capped at 4 KiB). The daemon remains alive, leaves existing stored versions untouched, and records the failure in `state.json` via `store.RecordAttempt`.

## 2. Politeness, Per-Host Limits, and Multi-Page `pages` Shape (R-18, R-19)

- **Identity:** Every HTTP request sends `User-Agent: TIDED/0.1 (+https://tided.io/bot)` naming TIDED and its operator/opt-out URL (§5.5).
- **`robots.txt`:** Fetched and cached per origin before any page request; `Disallow` rules are strictly enforced and `Crawl-delay` updates the effective per-origin interval on refresh (failing closed above `MaxCrawlDelay`).
- **Per-host pacing and concurrency:** Within a worker, each origin enforces both a configurable minimum inter-request interval (`host_interval` in `tided.toml`, default `250ms`, reserved atomically before sleeping) and a per-origin concurrency semaphore (`max_concurrent` in `tided.toml`, default `1`). Cross-module pacing across distinct modules targeting the same origin in one pass is a tracked supervisor follow-up.
- **`shape = "pages"`:** Crawls HTML links starting at `source` within the same origin and resolved seed path prefix up to `max_pages` (default `100`), applying `include` and `exclude` path regular expressions both before queuing and after same-origin redirects, honouring `robots.txt` and per-origin rate limits on every hop, propagating context cancellation rather than storing partial crawls, and storing each fetched page as a deterministic path under the module's version index.

## 3. Boilerplate-Stripped Change Detection (R-21)

For HTML modules (`page` and `pages`), `HTMLToText` parses HTML5 with `golang.org/x/net/html.Parse` and drops HTML comments (`<!-- ... -->`), `<script>`, `<style>`, `<noscript>`, `<svg>`, `<head>`, `<nav>`, `<footer>`, and `<template>` subtrees before normalizing whitespace and computing the content-addressed SHA-256 hash. Changes restricted to script nonces, comments, navigation bars, or footer timestamps hash identically to the previous version, store no new version directory, and leave `changed_since` unchanged while advancing `fresh_as_of`.

An `<aside>` can be a sidebar or a piece of the text, and the place decides. In the main part of the page it is read: documentation tools write their notes, warnings and footnotes as `<aside>`, and wikis their infoboxes. The main part is `<main>` (or `role="main"`), else an `<article>` that does not itself lie in an `<aside>`. Beside the main part it is dropped, as navigation is. On a page that marks no main part an `<aside>` is read too, unless more than three quarters of its letters and digits stand in links: that is a list of topics or posts. The front page of kernel.org is of this kind and keeps its whole table of releases in one. While the rest of such a page is still a script's empty shell (`thin_spa_shell`, or no text at all beside a script that runs), an `<aside>` is no sign that the page is there. It is left out, and the page stays `incomplete`.

An element the document marks `hidden` is left out as well, with everything in it, when the page has no means to show it: a draft, a message for an error that has not happened. A browser does not show it either.

A script can show any part of a page. The answer under a question and the panel of a tab are often marked `hidden` until a reader asks for them, and a framework that streams a page sends the article itself in a hidden element and moves it into place. Which part a script showed only a browser knows, so a page that holds a script keeps all of its text: a `<script>` of a type a browser runs, an event handler (`onclick` and its like) or a `javascript:` link. On a page without one, an element stays when a link (whatever stands before the `#` of its address) or an `aria-controls` names its `id` or that of an element around it, and so do `hidden="until-found"` and a `<body>` or `<html>` marked `hidden`.

Only the mark in the document is read. A plain fetch loads no stylesheet, so what only a stylesheet hides stays in the text, and what a stylesheet alone shows again is not in it. The rule holds for every text the keeper takes from HTML, the entries of a feed included.

## 4. Optional Headless Browser Render Tier (R-20, §5.2)

Modules may opt into JavaScript rendering with `render = true` in `tided.toml` (or `-render` on `tided add`):
- Browser discovery checks `TIDED_BROWSER` first (`none`/`disabled`/`off` explicitly forces missing-browser failure for deterministic testing), then standard executable Chrome/Chromium locations on macOS, Linux, and Windows.
- When `render = true` and no executable browser is found, TIDED fails closed with `errored: no browser` and never silently downgrades to plain HTTP.
- When a browser is found, `robots.txt` and per-origin rate limits are checked first. The browser then runs headless in a new profile and under TIDED's User-Agent, inside the isolated `fetch-worker` subprocess, with bounded output (`bytes_per_fetch`), capped stderr, and context timeout, preserving `CGO_ENABLED=0` across all three DR-002 build targets.
- TIDED steers the browser itself, with Chrome's DevTools protocol over two pipes (`--remote-debugging-pipe`): no port is opened and no library is added. It takes the steps of Chrome's own `--dump-dom` and `--screenshot`. It opens the page, waits for the load event, gives the page `render_wait` (5 s) of its own time, which stands still while an answer is on its way, and reads it. Chrome took these steps by itself up to `0.1.0-rc.2`, and what a page asked for in that time had no limit. A loopback page that loads itself again after a second was asked for 10,736 times by one render, which then ended as `timeout` with no text (Chrome 159.0.8154.113, macOS, 2026-12-30).
- A page decides what it asks for and how long it goes on. A render follows it so far:

  | What the page does | What a render does |
  |---|---|
  | It loads itself again, or goes back to an address. | Each address is loaded twice at most. A page that sets a cookie and loads itself again is read as it is the second time. What a redirect leads to and a form the page posts are held to the next row alone. |
  | It goes on from address to address. | It loads six documents at most, the first and the five more a plain fetch has for its redirects. Redirects, reloads and moves count together. |
  | It asks for data again as soon as it has some. | It asks for 500 things at most, the page and all its files together. |
  | It waits for a file that does not come, such as the script of a tracker. | The load event is waited for 30 s. A page that is parsed by then is read as it stands; one that is not ends as `timeout`. |
  | It goes on to another address. | The answer is waited for 30 s, and the page it brings has 30 s of its own to load. Without an answer the page stays where it is, and is read as it stands if it is parsed by then; one that is not ends as `timeout`. |
  | It always has an answer on its way, such as a live feed or a chat box. | After the load event the answers are waited for 10 s, or `render_wait` when that is longer. The page is then read as it stands. |
  | It opens a dialog. | The answer is no. |
  | It opens a window. | It gets none (`--block-new-web-contents`). Chrome blocks a window that nobody clicked for without this switch, and its headless shell does not. |

  A load that is not followed leaves the page on the document it shows, and that is read. Every frame of a page is counted by itself. What a frame from another site asks for after its first document, and what a worker asks for, Chrome handles outside the page: it is not counted, and it ends with the render. A first address that redirects without end is `redirect_refused`, as in a plain fetch. The whole render has 45 s and `render_wait` on top, the wait for the first answer included. Shortly before that is over a page that is parsed is read as it stands, whatever it still waits for; one that is not ends as `timeout`.
- For the text of a page the browser loads no images, media or fonts, as TIDED's own browser driver does not. Chrome is started with its images switched off (`--blink-settings=imagesEnabled=false`), so a page is not told that one failed: many pages answer that by asking for another. Media and fonts are refused when the page asks. A screenshot shows the page with all of them.
- One visit brings all that is asked for. A module with `render = true` and `tools = ["screenshot"]` gets its text and its picture from one page, which is loaded once.
- Every render starts Chrome with a new profile, and Chrome brings a new profile up to date: its components, its extensions and its list of trials. `--disable-background-networking` and `--disable-component-update` stop that, so a fetch does not ask for Chrome's own updates each time. Four small requests of Chrome's own stay: `clients2.google.com/time`, `accounts.google.com/ListAccounts`, `www.google.com/async/folae` and `www.gstatic.com/ohttp_gateway`. Both lists were read from Chrome's network log at the start of a render of a loopback page (Chrome 159.0.8154.113, macOS, 2026-12-29), with every other host name answered as not found, so what would follow an answer is not known.
- Chrome keeps the key for its cookies and saved passwords in the keychain of the person who runs it (the keyring on Linux), and asks for it when it starts, with a new profile as well. A render has no password to keep. `--use-mock-keychain` and `--password-store=basic` give Chrome a stand-in for that key. Where Chrome finds no keychain, macOS shows the dialog "Keychain Not Found"; TIDED's own browser driver starts Chrome with a `HOME` that has none and with the same two switches, and the system log has no such error for it. One lookup at the start stays with the switches in place (Chrome 159.0.8154.113, macOS, 2026-12-29); the log does not say what it asks for.
- Known boundary: `robots.txt` is checked on the initial URL before launch, and an error page is returned like the page itself, because the built-in browser does not report the HTTP status. Chrome's own page about an address that brought nothing is not returned: a page that sends its frame to one ends as `failed_retryable` with `render_failed`.

## 5. M2 Follow-Ups

None is open. The three this section listed were done by 2026-12-20: `shape = "news"` and `upkeep` read the network in children of their own (§1), credentials from environment variables (R-38) and a corporate root are held by `internal/fetch/auth_test.go`, and modules that share an origin share its pacing (`docs/decisions/DR-010-scale-engine-and-sharding.md`).
