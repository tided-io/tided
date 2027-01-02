# TIDED keeper: the knowledge engine, a daemon that keeps an agent's grounding current

> **`tided`**. GitHub `tided-io/tided`, home `tided.io`. A daemon on your machine fetches the
> sources you declare on a schedule, keeps what changed, and serves bounded reads with freshness
> attached over MCP. The keeper engine and its pluggable `fetch-worker` driver contract are open
> source ([docs/decisions/DR-003-open-source-scope-and-contracts.md](decisions/DR-003-open-source-scope-and-contracts.md)).
>
> **Status verified 2026-12-02:** `docs/PHASES.md` records M0, M1, M2.0, M2.3 (upkeep), and M2.4 (news)
> done; M2 fetch isolation, politeness, `shape = "pages"`, HTML5 boilerplate stripping, and
> fail-closed `render = true` pass host `sh hack/ci.sh` (`hack/acceptance/m2.sh`: `M2: met`, all 10
> packages `-race`), with `R-38` auth headers, corporate-root TLS fixture, and `news`/`upkeep`
> worker isolation tracked as open M2 follow-ups; M3 packaging is pending lab verification.
> Local proof of record runs through `sh hack/ci.sh`. Independent outside design review is pending.
> This design includes target contracts beyond implemented behavior. `docs/PHASES.md` cites its
> sections, and a phase with no section behind it is not a phase yet. Every fact below is marked
> ✅ verified (how, when), ⚠️ constrained (works, with a limit we design around) or ❌ excised
> (checked and dropped). Unmarked lines are design choices.

This document defines the open keeper daemon and its pluggable `fetch-worker` boundary
([docs/design/pluggable-drivers.md](design/pluggable-drivers.md)). External clients and custom
fetch drivers consume the same open manifest, CLI JSON, MCP, and `fetch-worker` contracts without
compiling private code into this repository.

## 0. Terms, defined once

| Term | Meaning |
|---|---|
| **source** | one thing on the network or on disk that TIDED fetches: a site, a docs tree, a feed, a folder, a repository |
| **module** | a source plus a schedule and a shape, declared in a manifest; the unit TIDED keeps current |
| **project** | a named bundle of modules declared in one checked-in `tided.toml`; chosen from the working directory |
| **manifest** | the `tided.toml` file; literal example in §6.1 |
| **version** | one stored fetch result of a module that differed from the previous one; unchanged fetches store nothing |
| **read** | one MCP `resources/read` of a path inside a module; bounded in bytes and tokens, read-only, exact |
| **fresh_as_of** | the UTC time of the last successful fetch that produced the content a read returns |
| **changed_since** | the UTC time the current version was stored when it replaced a prior version; omitted in the JSON read envelope and `""` in `tided status -json` on a first version |
| **source_as_of** | the date the source gives the content itself, with the basis of it (a header, a feed's newest entry, a file); absent when the source gives none (DR-007) |
| **stale** | a module whose last successful fetch is older than its schedule allows (with `[module.freshness]`: older than `fresh_for`, in the hours its source is open), whose last check failed, or that was invalidated since |
| **budget** | the ceilings a project sets on what TIDED may spend: bytes per fetch, bytes and tokens per read, tokens per day per harness; §6.4 |
| **harness** | the agent loop that attaches to TIDED over MCP: Claude Code, Cursor, Codex, a local-model loop |
| **reference harness** | our own local-model loop, in `harness/`: read-only and build forms, a task set with known answers, the rules that measured well; what someone with a harness of their own reads and adapts |
| **keeper** | the local TIDED daemon that maintains declared modules, stores content-addressed versions, enforces budgets, and serves bounded reads |

## 1. Context

TIDED is evaluated by whether maintained local sources reduce repeated lookup and manual upkeep
while preserving exact, current, verifiable evidence (`sha256`, `source`, `fresh_as_of`,
`changed_since`).

Model Context Protocol is the attachment point. The 2025-06-18 specification defines
`resources/read` as a request carrying one `uri` and a result carrying `contents[]` with `uri`,
`mimeType` and `text` (or `blob`), and makes subscriptions optional (`resources.subscribe`
capability, `notifications/resources/updated`). ✅ verified 2026-11-08 at
<https://modelcontextprotocol.io/specification/2025-06-18/server/resources>. The official Go SDK,
`github.com/modelcontextprotocol/go-sdk`, is "maintained in collaboration with Google" and at
v1.7.x. ✅ verified 2026-11-08 (`go list -m -versions`, repository About text).

A small model makes the need sharper. On the maintainer's bench (2026-11-02; a sparse 30B model at
4-bit on an M4 Max; twelve repository questions, three runs each; `harness/README.md`) the same model
went from 67% solved to 100% as the harness bounded what it saw and demanded sourced facts; it never
got better at remembering. The use-case test (`harness/usecases/`) shows the other half of the cost:
on live questions the same model with a raw fetch tool answered correctly but spent from one
thousand to forty-four thousand tokens per answer depending only on the size of the page around the
fact (first rows, Mac, 2026-11-10, in `harness/usecases/README.md`); the bounded read exists to make
every one of those cost what the smallest did. A small model is a bounded reasoner: the harness decides what it sees and how much; the
model plans the calls. Curating that context from outside the model, continuously, is a daemon with a
schedule and a manifest. TIDED provides both halves: the daemon that keeps grounding current and
bounded, and the reference harness (`harness/`) that demonstrates a small local model doing
grounded work over `tided mcp`. Other harnesses and downstream verification pipelines attach over
the exact same bounded read and CLI JSON interfaces.

**Decisions locked.** (1) The daemon never codes, never runs a tool, never owns the agent's shell;
it answers bounded read-only questions about sources it keeps current. (2) One daemon per machine,
one fetch per shared source, every project served from it. (3) Zero capability gates and zero
per-page or per-query billing on open core (`DR-003`). (4) The open keeper is complete locally
for one person or open-source project, for nothing, forever.

## 2. The core constraint

**The keeper controls what the model sees and never executes its actions.** Everything bends to that:
reads are exact and bounded, the daemon holds state the model cannot, and nothing in the keeper
ranks, answers or chats. The facts the design rests on:

| Constraint | Fact | Status |
|---|---|---|
| Attach by one MCP entry | `resources/read` → `contents[]{uri, mimeType, text}`; subscriptions optional | ✅ spec read 2026-11-08 |
| Freshness on every read | the spec has no freshness field on `contents[]`; resource *definitions* carry `annotations.lastModified` | ⚠️ freshness travels in a JSON envelope inside `text` (§6.2); a listed resource does not carry it |
| One static Go binary, no cgo in the daemon | Go 1.27.3 `darwin/arm64` on the development machine; go-sdk v1.7.x resolves | ✅ `go version`, `go list -m -versions`, 2026-11-08 |
| Rendered pages need a browser | chromedp "starts a browser and talks to it through a pipe"; it downloads none | ⚠️ render tier is optional per module; HTTP-only when no Chrome is found (§5.2) |
| First run on a fresh Mac without a Gatekeeper warning | `stapler` supports "UDIF disk images, code-signed executable bundles, and signed flat installer packages"; a bare executable takes no staple | ⚠️ the CLI is notarized and checked online on first run; the app bundle is stapled (§5.3) |
| `brew install` on day one | a third-party tap has no notability bar; homebrew-core wants 30 forks, 30 watchers or 75 stars, 225 stars / 90 forks / 90 watchers when the owner submits, and no repository under 30 days old | ✅ docs.brew.sh read 2026-11-08 (§5.4) |
| A signed binary through brew | a formula "must either build from source or install portable, platform-independent output"; "platform-specific binary-only software belongs in a cask"; a tap may hold a `Casks/` directory; the `binary` stanza links into `$(brew --prefix)/bin` | ✅ docs.brew.sh read 2026-11-08 |
| Runs at login without root | launchd's per-user `gui/<uid>` domain; agents load from `$HOME/Library/LaunchAgents` | ✅ `man launchctl`, macOS 26, 2026-11-08 |
| Politeness is enforced, not suggested | `robots.txt` honoured for every driver; per-host interval and concurrency; a user agent that names the project; one operator-held, marked `robots.txt` opt-out | design choice (§5.5, DR-011) |
| Spend is bounded before it happens | bytes per fetch, bytes and tokens per read, tokens per day per harness, all in the manifest | design choice (§6.4); the hard part is counting tokens the harness will see, not refusing |

## 3. Architecture

> **Status.** `tided daemon` exists today as a foreground loop
> (`tided daemon [-project P] [-tick 10s] [-stop-without-store]`), and `tided mcp` currently reads
> the store directly, in process. The unix socket, the socket API, the thin MCP client and the
> launchd agent drawn below are planned (M3) and not yet implemented; see `docs/PHASES.md`.

```
harness (Claude Code · Cursor · Codex · a local-model loop · the reference harness in harness/)
   │  MCP over stdio
   ▼
tided mcp  ── thin client; picks the project from the working directory; no store access (planned; reads the store directly today)
   │  unix socket  ($HOME/Library/Application Support/tided/tided.sock)  (planned, not yet implemented)
   ▼
tided daemon  (one per machine; launchd gui/<uid> (planned); no root at any point)
   ├─ manifest loader      every tided.toml the user has added; one module table, deduped by source
   ├─ scheduler            one tick per module per schedule; jitter; backoff on errors
   ├─ fetch supervisor     starts one fetcher process per fetch; kills it on timeout or crash
   ├─ store                content-addressed versions per module; fresh_as_of / changed_since
   ├─ budget               counts bytes and tokens per read, per harness, per day; refuses over ceiling
   └─ socket API           read · list · status · add · remove, used by the CLI, the MCP client and the app (planned)
         │ pipe
         ▼
fetcher (separate process; can fetch and parse, cannot read the store or other modules)
   ├─ http tier            net/http, robots, per-host limits, boilerplate strip, content hash
   └─ render tier          headless Chrome/Chromium, steered over a pipe (optional per module)
         │
         ▼
sources: sites · docs trees · feeds · folders · repositories
```

Data flows one way: sources → fetcher → store → read. The harness never reaches a source through
TIDED, and the fetcher never reaches the store; the daemon stands between them and owns both
boundaries.

## 4. Components

| Component | Responsibility | Package or path |
|---|---|---|
| CLI & daemon | `tided add · fetch · daemon · status · read · grep · sync · mcp · upkeep · fetch-worker`; starts daemon if absent; runs scheduler and fetch supervisor | `cmd/tided/` |
| manifest | parse and validate `tided.toml`; project from cwd; dedupe sources across projects | `internal/manifest/` |
| store | atomic content-addressed versions on disk; locks; hashes; `fresh_as_of`, `changed_since`, `source_as_of`; retention; diffs and removals between versions | `internal/store/` |
| freshness | when a source is open, when it is asked, and how its content stands (`fresh`, `stale_held`, `missing`, `silent`) | `internal/freshness/` |
| envelope | bounded JSON read envelope (`sha256`, `source`, `content_type`, binary withholding, truncation, refusals); the frame that parts it from the text of the source (DR-008) | `internal/envelope/` |
| fetch | isolated `tided fetch-worker` subprocess: HTTP tier (`page`, `pages`, `raw`, `links`, `feed`, `json`), folder sync, fail-closed render tier, per-origin pacing, HTML5 boilerplate strip | `internal/fetch/` |
| reader | files into text before they are stored: `csv`, `json-select`, and isolated external `tided-reader-<slug>` programs (DR-009) | `internal/reader/` |
| robots | `robots.txt` parser with longest-match `Allow`/`Disallow` and `Crawl-delay` policy | `internal/robots/` |
| budget | ceilings from the manifest; counters per harness per UTC day; refusal shape | `internal/budget/` |
| mcp | MCP stdio server: `resources/list`, `resources/read`, `tided_list`, `tided_read`, `tided_grep`, `tided_versions`, `tided_diff`, `tided_removals`, and the opt-in `tided_fetch` | `internal/mcpserver/` |
| news | bounded news feed/article retention, revisions, and raw evidence | `internal/news/` |
| upkeep | bounded local reference upkeep bridge (`tided upkeep`) | `internal/upkeep/` |
| acceptance | one script per phase gate, dispatched via `hack/acceptance/phases.json` from `sh hack/ci.sh` | `hack/acceptance/` |
| reference harness | local-model loop in two forms, task set about this repository, fixture site, measured rows; Python, no dependencies beyond a chat server | `harness/` |
| external clients (separate) | optional UI or orchestrator clients (`DR-003`) speaking the open keeper contracts | separate repositories |

## 5. Host platform realities

The platform does one thing and a system often asks for another. These are the places where TIDED
meets the host, with what was checked.

### 5.1 Platform tiers (DR-002)

macOS 26 on Apple silicon is tier 1 for the CLI and the app. Linux is tier 1 for the CLI and MCP
only. Windows is tier 2: built by the same CI, best-effort, HTTP fetch only until headless is
proven there. The daemon's acceptance script builds all three targets or the change does not merge.

### 5.2 Browsers

The optional render tier starts an installed Chrome or Chromium binary inside `tided fetch-worker`,
headless and in a new profile, and steers it with the DevTools protocol over two pipes
(`docs/design/m2-fetch-isolation.md` §4). M2 began with Chrome's own `--dump-dom`
(`docs/findings-m2.md`), which sets no limit on how often a page loads itself again. The client is a
few hundred lines on the standard library, so `chromedp` stays out and the `CGO_ENABLED=0` static
builds stay clean across all three targets. (Note: `chromedp` was also checked 2026-11-08 at
<https://github.com/chromedp/chromedp> and likewise downloads no browser.) The render tier depends
on a Chrome or Chromium already on the machine; a module that asks for `render = true` on a machine
without one fails closed with `errored: no browser` and never silently downgrades to plain HTTP.
Known limitation: `robots.txt` is checked on the initial URL before launch, and an error page is
returned like the page itself, because the HTTP status is not reported.

### 5.3 Signing, notarization, Gatekeeper

- `codesign` with `-o runtime` (hardened runtime) and `--timestamp` before notarization. ✅ flags
  verified in `man codesign`, macOS 26, 2026-11-08.
- `xcrun notarytool submit <archive>` takes an archive, so the CLI is zipped for submission. ✅
  `notarytool submit --help`, 2026-11-08.
- `xcrun stapler staple` supports "UDIF disk images, code-signed executable bundles, and signed
  flat installer packages". ✅ `stapler staple --help`, 2026-11-08. A bare CLI binary therefore
  carries no stapled ticket; Gatekeeper fetches the ticket online on first run. The desktop app is
  a bundle and is stapled. If offline first-run of the CLI ever matters, the answer is a signed
  `.pkg`, which can be stapled; decided at M3 by trying it on a fresh VM.
- Whether a brew or `install.sh` download carries `com.apple.quarantine` is checked at M3 with
  `xattr -p com.apple.quarantine <binary>` on the test VM, not assumed either way.
- Go links its own TLS (`crypto/tls`) and reads trust roots from the system store on Darwin, so the
  binary does not depend on which libssl the host ships. Reported (Go standard library
  documentation); confirmed at M2 by fetching through a corporate-root fixture.

### 5.4 Homebrew

Verified 2026-11-08 at <https://docs.brew.sh/Package-Acceptance-Policy>,
<https://docs.brew.sh/Acceptable-Formulae>, <https://docs.brew.sh/How-to-Create-and-Maintain-a-Tap>
and <https://docs.brew.sh/Cask-Cookbook>:

- homebrew-core notability: "at least 30 forks, 30 watchers or 75 stars"; "at least 90 forks, 90
  watchers or 225 stars for a self-submission by the repository owner"; "a code repository less than
  30 days old is normally not eligible". A formula "must either build from source or install
  portable, platform-independent output"; "proprietary or platform-specific binary-only software
  belongs in a cask".
- A third-party tap has no such bar: software that does not meet the official criteria "can
  generally be maintained in a third-party tap". The repository name starts with `homebrew-` so
  `brew tap tided-io/tided` works; `brew install tided-io/tided/tided` adds the tap itself.
- "Casks can be included in taps with formulae, or in a tap with just casks", in a `Casks/`
  directory. The `binary` stanza links a file "into the `$(brew --prefix)/bin` folder on
  installation".

Consequence: the signed, notarized CLI ships as a **cask in our own tap** from day one. A formula
that builds from source can sit beside it for people who want that. homebrew-core is a later,
optional step once the public repository has the age and the stars, and never a prerequisite.

### 5.5 Politeness and identity on the network

`robots.txt` is fetched and honoured per host before any page. Per-host concurrency and minimum
interval are enforced in the fetcher and configurable per module. The user agent
(`TIDED/0.1 (+https://tided.io/bot)`) names the project and links to a page that says what the
daemon is and how to opt out.

The keeper enforces this for the URL it dispatches to any driver. For an external driver
(`driver = "<slug>"`) it checks `robots.txt` in a child of its own executable, paces that check and
the dispatch per origin before the driver process starts, and hands the driver the URL it checked,
so whether a driver is started never depends on code in that driver
([DR-011](decisions/DR-011-keeper-driver-gate-and-robots-opt-out.md),
`docs/design/driver-gate-and-robots-opt-out.md`). Requests a driver makes beyond that URL are the
driver's to check; the driver contract requires it. A web source is an absolute `http` or `https`
URL with a host name and no embedded credentials; its authority and path are written one way
before the check and before the request, so one origin has one clock and one path has one verdict
however they are spelled. A source handed to an external driver has its host in ASCII.

`robots.txt` is on by default and has one off switch, held by the operator of the machine: the
environment variable `TIDED_ROBOTS_OPT_OUT`, a list of hosts (`example.org`, `*.example.org`, or
`*`). No manifest key, flag, MCP argument or worker request field sets it, so a repository, a page
or a model cannot turn enforcement off. Each stored version fetched under it carries
`robots_policy = "operator_opt_out"`, and every way of reading that version reports it:
`tided status`, the read envelope, `tided versions`, `tided diff`, `tided removals`, `tided grep`,
a one-shot `tided fetch` and the discovery report. An invalid value stops every fetch the list
could apply to, with an error that names the entry. `host_interval`, `max_concurrent`, the user
agent, byte ceilings and the SSRF guard have no off switch; a `Crawl-delay` is part of `robots.txt`
and is not read for an opted-out host. One development switch narrows the guard: with
`TIDED_ALLOW_LOOPBACK=1` loopback addresses are permitted, for fixtures on the same machine;
private, link-local and metadata addresses stay blocked.

### 5.6 launchd

The daemon is a per-user LaunchAgent at `$HOME/Library/LaunchAgents/io.tided.daemon.plist`, loaded with
`launchctl bootstrap gui/<uid>` and removed with `launchctl bootout` via `tided install` / `tided uninstall`
(and per-user `systemd --user` units on Linux). ✅ domains verified in `man
launchctl`, macOS 26, 2026-11-08. No LaunchDaemon, no root, no privileged helper: a stale read is
never worth a privilege. `tided uninstall` removes the agent and stops the running daemon while
leaving the store intact unless `--purge` is passed.

The service file carries the `PATH` of the shell that ran `tided install`, and what that shell has set
of `TIDED_BROWSER`, `TIDED_DRIVER_*`, `TIDED_READER_*`, `NODE_PATH` and `PLAYWRIGHT_BROWSERS_PATH`.
launchd starts a service with `/usr/bin:/bin:/usr/sbin:/sbin`, where no driver and no reader is. A
variable that changes the rules of a fetch (`TIDED_ROBOTS_OPT_OUT`, `TIDED_ALLOW_LOOPBACK`) is left out:
an operator writes it into the file, where another `tided install` keeps it, as it keeps every variable
it does not write itself.

The service file sets `MaterializeDatalessFiles`, because a folder the daemon reads can be a cloud
folder. macOS refuses a background service a file whose content is only in the cloud
(`resource deadlock avoided`); with the key it brings the content back before the read. ✅
`man launchd.plist`, and `getiopolicy_np` in two test jobs: off without the key, on with it; macOS
26, 2026-12-28.

## 6. Schemas and contracts, written out

### 6.1 The manifest, `tided.toml`

```toml
# tided.toml — checked into the repository; a clone gets the same grounding
[project]
name = "k3sm"                       # unique on this machine; tided mcp picks it from the cwd

[[module]]
name = "k3sm-docs"
source = "https://k3sm.io/docs/"    # site: fetched by link-walk under this prefix
schedule = "1h"                     # Go duration; stale when the last success is older than this
shape = "pages"                     # page | pages | raw | links | feed | json | folder | news (repo planned)
render = false                      # true needs a Chrome on the machine (§5.2)
max_pages = 500
include = ["^/docs/"]               # path regexes; empty = everything under source
exclude = ["\\.pdf$"]
keep_versions = 50                  # stored versions kept; oldest pruned after each successful fetch

[[module]]
name = "advisories"
source = "https://github.com/advisories.atom"
schedule = "30m"
shape = "feed"

[[module]]
name = "rates"
source = "https://example.org/rates.csv"
schedule = "15m"
shape = "raw"
reader = "csv"                      # csv | json-select | an installed tided-reader-<slug>

[module.reader_options]
columns = ["date", "value"]

[module.freshness]                  # when the source publishes; absent = always
timezone = "Europe/Berlin"
days = ["mon", "tue", "wed", "thu", "fri"]
hours = ["07:00-19:00"]
fresh_for = "4h"                    # in open hours

[[module]]
name = "notes"
source = "./docs"                   # folder: relative to the manifest; refreshed on change
shape = "folder"

[budget]                            # §6.4; every key optional; the defaults are these
bytes_per_fetch = "8MB"
bytes_per_read  = "256KB"
tokens_per_read = 8000
tokens_per_day  = 400000            # per harness, UTC day
```

Rules: `name` is unique within the project; `source` plus `shape` is the dedupe key across
projects; a shared source is fetched once on the shortest schedule any project asks for. The keys of
a source that publishes at set times, and those of the readers, are in
[user/kept-sources.md](user/kept-sources.md). One is for programs that write a manifest:
`packed_mask`, the days and hours as the one number they compile to (`internal/freshness`).

### 6.2 The MCP contract

Resources are listed as `tided://<project>/<module>/<path>` with `mimeType` `application/json`, the
type of the envelope a read returns. MCP also exposes `tided_list`, `tided_read`, `tided_grep`,
`tided_versions`, `tided_diff` and `tided_removals`. A read returns two content blocks. The first is
the JSON envelope, so exact provenance and freshness travel with the content on every client. The
second is the text of the source between `<tided-data id="<nonce>">` tags, so that a page cannot pass
its words off as the keeper's (DR-008). With `framing = "none"`, the default of the command line, a
read is one JSON object with the text in `content`:

```json
{
  "schema": "tided.envelope/v1",
  "uri": "tided://k3sm/k3sm-docs/docs/user/install.md",
  "source": "https://k3sm.io/docs/",
  "sha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
  "content_type": "text/plain",
  "fresh_as_of": "2026-11-08T14:00:12Z",
  "changed_since": "2026-11-07T22:00:04Z",
  "stale": false,
  "framing": "none",
  "bytes": 18231,
  "tokens_estimate": 4310,
  "truncated": false,
  "content": "# Installing k3sm\n..."
}
```

A single page, file or feed whose source dates it adds `source_as_of` and `source_as_of_basis`
([design/time-fields.md](design/time-fields.md)).

Binary payloads (PDFs, archives, raw bytes that are not UTF-8; excluding `image/svg+xml`) set `"binary": true`,
`"content": ""`, and `"tokens_estimate": 0` while preserving `sha256`, `source`, `content_type`,
and `bytes`. A read or `tided_grep` over budget returns the same envelope with `content` empty,
`truncated: true` and a `refused` field naming the ceiling (`"refused": "tokens_per_day"`).
Nothing else is ever returned: no ranking, no summary, no answer. When the client has declared
`resources.subscribe`, a new version sends `notifications/resources/updated` for its URI.

The server sends `instructions` in its `initialize` result and names a situation in every tool
description, so an attached agent knows which tool to call when (R-64). The default server has no
network path. `tided mcp -fetch` is the operator's opt-in for one more tool, `tided_fetch`: one
page per call, bounded and typed, answered under DR-008 delimited framing (R-65, DR-012).
`-default-project` names the project for a user-level registration (R-66), and `tided agent
install` writes that registration, the skills and an optional hook for Claude Code, Codex and
Antigravity (R-67). Design: [design/agent-attach.md](design/agent-attach.md).

### 6.3 `tided status`

```
PROJECT  MODULE      SHAPE   SCHEDULE  LAST FETCH            STATE   VERSIONS  CHANGED SINCE
k3sm     k3sm-docs   pages   1h        2026-11-08 14:00:12Z  fresh   41        2026-11-07 22:00:04Z
k3sm     advisories  feed    30m       2026-11-08 13:58:51Z  fresh   112       2026-11-08 13:28:51Z
k3sm     notes       folder  on-change 2026-11-08 09:12:03Z  fresh   7         2026-11-08 09:12:03Z
secops   ct-logs     feed    15m       2026-11-08 12:01:00Z  STALE   903       -  (3 errors: 429 from host)
```

### 6.4 Budget

Counting tokens the harness will see is the hard part; refusing is easy. The estimator is a byte
ratio per `mimeType` calibrated at the M0 spike against a real tokenizer and recorded in
`docs/findings-m0.md`; the envelope reports it as `tokens_estimate`, never as a count. Per-day
counters are per harness (the MCP client's declared name) in the store, reset at UTC midnight. A
refusal is a normal read result (§6.2), never an MCP error, so a harness keeps running.

### 6.5 The store

```
$HOME/Library/Application Support/tided/
  daemon.log
  blobs/<sha[:2]>/<sha256>    content-addressed; one copy for all versions and modules (DR-010)
  modules/<project>/<module>/
    manifest.json             source, shape, schedule, render, reader, freshness
    versions/<rfc3339>/       one directory per stored version
      index.json              paths → sha256, bytes, mimeType; content root; the source's date
    removals.jsonl            what went between two versions (R-58)
    state.json                last_attempt, last_success, errors, fresh_as_of, changed_since, source_as_of
  budget/<harness>/<utc-day>.json
```

Retention is per module (`keep_versions`, default 50, minimum 1); the daemon prunes the oldest
versions beyond the limit, never the latest, after each successful stored fetch. A pruned version is
renamed to a hidden `.trash-` directory before removal, so `index.json` of a visible version never
points at deleted blobs. `shape = "news"` keeps its fixed two snapshots instead and rejects
`keep_versions`. `state.json` `versions` counts versions written, not versions retained.

## 6a. Repository boundaries and open contracts

| Repository / surface | Visibility & Role | Contract with `tided-io/tided` |
|---|---|---|
| `tided-io/tided` | Open core (Apache-2.0 at public launch): keeper CLI, daemon, MCP server, store, `fetch-worker` protocol, standard open drivers, reference harness | Owns `tided.toml`, JSON read envelope (§6.2), `tided status -json`, and `fetch-worker` JSON wire contracts (`docs/design/pluggable-drivers.md`); verified by `sh hack/ci.sh` |
| `tided-io/tided.io` | Public landing and documentation site (`https://tided.io`) | Static HTML preview and docs; links to `tided-io/tided` without claiming unshipped features |
| Downstream open consumers (coding agents, statutory verification pipelines) | Independent open repositories | Consume `tided.toml`, `tided status -json`, `tided read`, and `tided mcp`; zero private coupling (`examples/us-federal-tax/`) |
| External clients and custom drivers | Separate repositories (`DR-003`) | Attach strictly over the same documented `fetch-worker`, CLI JSON, and MCP contracts; zero proprietary code compiled into `tided-io/tided` |

## 7. Build roadmap, as slices

Each phase is one thin end-to-end slice with a proving command (`docs/PHASES.md`); the design
sections it rests on are named.

| Phase | Slice | Design |
|---|---|---|
| M0 | `tided add <url>` → daemon fetches on schedule → `tided status` → one MCP read with the envelope | §3, §4, §6.2, §6.3, §6.5 |
| M1 | `tided.toml` per project; project from cwd; folder and feed shapes; one fetch per shared source; the budget keys read and enforced; the reference harness run through `tided mcp` against this repository | §6.1, §6.4, `harness/` |
| M2 | isolated `tided fetch-worker` process; robots; per-host limits; HTML5 boilerplate-stripped change detection; `shape = "pages"`; optional fail-closed render tier; M2.3 upkeep and M2.4 news | §3, §5.2, §5.5, `docs/design/m2-fetch-isolation.md` |
| M3 | tap with a cask; signed and notarized CLI; `install.sh`; launchd agent; fresh-VM test | §5.3, §5.4, §5.6 |
| M5, M6 | pluggable driver config, open module registry spec, Apache-2.0 launch, docs site, `CHANGELOG.md` | `ROADMAP.md`, `docs/design/pluggable-drivers.md` |

## 8. Risks, how each was checked, and the mitigation

| Risk | Checked how | Mitigation |
|---|---|---|
| Freshness fields get lost in a client that shows only `text` | spec read: no freshness field on `contents[]` | the JSON envelope in `text` carries them on every client (§6.2) |
| Token estimate is wrong enough to blow a harness's window | not yet measured | calibrate per `mimeType` at M0 against a real tokenizer; report as an estimate; ceilings default low |
| Hostile page crashes the parser | design: parser in the fetcher process | the fetcher can fetch and parse only; the daemon reports `errored`, the store is untouched (M2 acceptance) |
| CLI shows a Gatekeeper warning on a fresh Mac | `stapler` supports no bare executables | notarized, checked online at first run; app bundle stapled; `.pkg` fallback tried at M3 |
| `brew install` blocked by a notability bar | docs.brew.sh read | our own tap with a cask; core never a prerequisite |
| No Chrome on the box | chromedp README | render tier optional per module; `errored: no browser`, never a silent downgrade |
| Fetching makes us a bad citizen, and later a liable one | design | robots, per-host limits and a named user agent in the open engine before any hosted tier exists |
| Solo-maintainer bandwidth | not measurable | red skeleton gates: nothing is green by accident |

## 9. Verification

- `sh hack/ci.sh` is the single local proof-of-record commit gate (no hosted `.github/workflows/`):
  it checks workflow hygiene, `sh hack/check.sh`, `gofmt`, `go vet`, three-target `CGO_ENABLED=0`
  cross-builds (`darwin/arm64`, `linux/amd64`, `windows/amd64`), `go test -race ./...`, the
  `hack/acceptance/phases.json` gate dispatcher, `hack/acceptance/statutory_sources.sh`, and DCO
  `Signed-off-by:` trailers on branch commits.
- `hack/acceptance/m<N>.sh` is the proof per phase; `hack/acceptance/phases.json` maps gates to
  scripts; a skeleton always exits 1; manual lab gates report `pending lab` unless `TIDED_LAB=1`.
- `codesign -dv --verbose=4 <binary>` shows `runtime` in flags; `spctl --assess --type execute
  <binary>` on the fresh VM; `xattr -p com.apple.quarantine <binary>` recorded either way.
- `brew install tided-io/tided/tided` on the fresh VM leaves `tided status` working; `brew
  uninstall` then `tided uninstall` leave no agent and no socket.
- `harness/toolcalls.py --root . --runs 3` with the sourced-facts rule, first against the tree
  directly and then through `tided mcp` (M1): the summary rows go in `harness/README.md`, dated, with
  the model and the machine; a figure without a row is not a claim.
- `harness/usecases.py --arms alone,fetch,tided` (M1): the use-case test, truth read from each live
  source at run start; the `tided` arm correct on no fewer tasks than raw fetch, with a cost that
  does not grow with the source (its dearest task within twice its cheapest, R-36); the rows go in
  `harness/usecases/README.md`.
- `hack/check.sh` is clean before every commit (names, private paths, money).

## 10. Decisions

- [DR-001](decisions/DR-001-independent-and-clean-room.md), independent and clean-room: public
  sources and our own fetches only; nothing imported.
- [DR-002](decisions/DR-002-go-daemon-and-worker-boundary.md), Go daemon, static `CGO_ENABLED=0`
  builds, bounded worker process boundary, and platform tiers.
- [DR-003](decisions/DR-003-open-source-scope-and-contracts.md), open-source scope, Apache-2.0
  licence, and wire-contract boundary: keeper CLI, daemon, `tided.toml`, store, budgets, MCP, and
  `fetch-worker` driver contract with standard open drivers stay open source (Apache-2.0 at public
  launch, zero capability gates, zero per-page meters); external clients, orchestrators, and custom
  fetch drivers attach strictly over the documented wire contracts.
- [DR-006](decisions/DR-006-structural-capture-and-policy-export.md), structural HTML5 extraction
  (`shape = "components"`, `tided parse`), modular crawler core modes (`driver`, `render_wait`,
  `capture`, `tools`), and decoupled formula-gate export (`tided features`, optional `tided gate`)
  with honest JSON `null` missingness and zero compile-time policy-engine dependency.
