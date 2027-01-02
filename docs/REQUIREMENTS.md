# Requirements

What TIDED must do, numbered so a phase, a test and a review can point at one line. Each row names
the phase that delivers it and the design section that says how (`docs/DESIGN.md`). The platform
and distribution facts the rows rest on are in §B with the source and the date each was read.
Terms are defined once in `docs/DESIGN.md` §0.

Requirements baseline: v0.1, 2026-11-08; status verified 2026-12-21 (`sh hack/ci.sh` GREEN on
macOS `darwin/arm64`, Go 1.27). `docs/PHASES.md` records M0, M1, and M2 (including M2.1–M2.8,
`R-38` auth headers, corporate-root TLS CA loading, `news-worker`/`upkeep-worker` isolation,
`DR-007` freshness/corridor/relocation, `DR-008` MCP framing/exposure, `DR-009` readers/history/diff/removals,
`R-13` MCP `resources.subscribe`, and adaptive fetch recipes) as **done**; M3 packaging software
deliverables (`tided install`/`uninstall`, `install.sh`, `hack/release.sh`, Homebrew tap templates)
are shipped while Developer ID signing/notarization and the fresh-macOS-VM Gatekeeper check remain
`pending lab`. Automated checks run through `sh hack/ci.sh` and `hack/acceptance/phases.json`.

These phase-bound rows cover the open keeper, its pluggable `fetch-worker` driver contract
(`docs/design/pluggable-drivers.md`), and the reference harness (`harness/`). External UI clients
and custom fetch drivers live in separate repositories and attach over the same open contracts
([DR-003](decisions/DR-003-open-source-scope-and-contracts.md)).

## A. Requirements

### A.1 Keeping sources current

| R | Requirement | Phase | Design |
|---|---|---|---|
| R-01 | `tided add <url>` declares a module with a source, a schedule and a shape, and starts the daemon if it is not running | M0 | §4, §6.1 |
| R-02 | The daemon fetches each module on its schedule and stores a version only when the content changed | M0, M2 | §6.5 |
| R-03 | `tided status` shows every module with its last fetch time and fresh or stale against its schedule | M0 | §6.3 |
| R-04 | A module's errors are reported in status with the last cause; an erroring module never blocks another | M0 | §6.3 |
| R-05 | One daemon per machine serves every project; a source shared by two projects is fetched once, on the shortest schedule asked for | M1 | §6.1 |
| R-06 | Shapes: `page`, `pages` (same-origin prefix crawl), `raw`, `links`, `feed` (RSS or Atom), `json`, `components` (structured HTML5 `tided.page-components/v1`), `folder` (local directory), and `news` (implemented); `repo` (git repository, planned) | M1, M2, M2.5 | §6.1, [Page components](design/page-components.md) |

### A.2 The manifest

| R | Requirement | Phase | Design |
|---|---|---|---|
| R-07 | A checked-in `tided.toml` declares a project's modules; a clone of the repository gets the same grounding | M1 | §6.1 |
| R-08 | `tided mcp` started in a directory serves that directory's project; no flag needed | M1 | §6.1 |
| R-09 | The manifest validates on load; a bad manifest names the line and the rule and loads nothing from that file | M1 | §6.1 |

### A.3 Reads over MCP

| R | Requirement | Phase | Design |
|---|---|---|---|
| R-10 | `tided mcp` is an MCP server over stdio; resources are listed as `tided://<project>/<module>/<path>` | M0 | §6.2 |
| R-11 | Every read returns `fresh_as_of`, `changed_since`, `stale`, `bytes`, `tokens_estimate` and `truncated` with the content, in the envelope in §6.2, on every client | M0 | §6.2 |
| R-12 | Reads are exact and bounded: the path asked for, cut at the byte and token ceilings, never ranked, summarised or answered | M0 | §2, §6.2 |
| R-13 | A client that declares `resources.subscribe` receives `notifications/resources/updated` when a module stores a new version (implemented in `internal/mcpserver/subscribe.go`, honoring `exposure = "structured"`) | M2 | §6.2 |

### A.4 Budget

| R | Requirement | Phase | Design |
|---|---|---|---|
| R-14 | The manifest carries ceilings for bytes per fetch, bytes per read, tokens per read and tokens per day per harness, with the defaults in §6.1 | M1 | §6.4 |
| R-15 | A read over a ceiling is refused as a normal read result naming the ceiling, never as an MCP error | M1 | §6.2, §6.4 |
| R-16 | The token estimator is calibrated per `mimeType` against a real tokenizer at the M0 spike and the method is recorded in `docs/findings-m0.md`; it is always reported as an estimate | M0 | §6.4 |

### A.5 Fetch isolation and politeness

| R | Requirement | Phase | Design |
|---|---|---|---|
| R-17 | Fetching runs in a separate process that can fetch and parse and cannot read the store or any other module | M2 | §3 |
| R-18 | `robots.txt` is honoured per host; per-host concurrency and minimum interval are enforced and configurable per module | M2 | §5.5 |
| R-19 | The user agent names the project and links to a page that says what the daemon is and how to opt out | M2 | §5.5 |
| R-20 | A render tier (a Chrome found on the machine) is selectable per module; a module that asks for it on a machine without one is reported `errored: no browser` | M2 | §5.2 |
| R-21 | Change detection is by content hash after boilerplate stripping; an unchanged page stores no version | M2 | §6.5 |
| R-59 | The keeper checks `robots.txt` for the dispatched URL in a child of its own executable and paces that check and the dispatch per origin (`host_interval`, `max_concurrent`, `Crawl-delay`) before it starts any binary that is not its own worker: an external `tided-driver-<slug>` fetch or discovery driver, or a worker replaced through `TIDED_WORKER_BIN`; the binary receives the URL the keeper checked; a disallowed, unverifiable or unparseable source returns an error and the process is never started | M2.9 | §5.5, [DR-011](decisions/DR-011-keeper-driver-gate-and-robots-opt-out.md), `docs/design/driver-gate-and-robots-opt-out.md` |
| R-60 | `robots.txt` enforcement has one off switch, the operator-held environment variable `TIDED_ROBOTS_OPT_OUT` (exact host, `*.domain`, an IP literal, or `*`), which no manifest key, flag, MCP argument or worker request field can set; each stored version fetched under it carries `robots_policy = "operator_opt_out"`, set by the keeper alone and reported by `tided status`, the read envelope, `tided versions`, `tided diff`, `tided removals`, `tided grep`, a one-shot `tided fetch` and the discovery report; an invalid value stops every fetch the list could apply to, with an error naming the entry | M2.9 | §5.5, [DR-011](decisions/DR-011-keeper-driver-gate-and-robots-opt-out.md) |
| R-61 | Every worker response says what happened as data: `outcome` (`fetched`, `unchanged`, `incomplete`, `failed_retryable`, `failed_permanent`, `failed_config`), the HTTP `status`, one `reason` from a closed list, `retry_after_s` and counted `signals`; reasons come from status codes, headers, Go error types and document counts, never from matching text; `tided fetch <url> -json` prints the typed result with one `next` step for failures as well as successes | M2.10 | `docs/design/typed-fetch-results.md` |
| R-62 | `tided fetch <url> -auto` fetches over HTTP, once more when a `429` or a `503` names a pause of at most 10 s, and lets the escalation policy choose the one next step: the shipped `graphula/v1` graph when a `graphula` binary is installed, a Go table held equal to it otherwise, or an operator graph passed with `-graph`; it makes at most one browser fetch and one probe, each through the isolated workers, the keeper `robots.txt` gate and per-origin pacing, records every hop, and reports a refusal the source stated as refused | M2.10 | `docs/design/typed-fetch-results.md` §3.6 |
| R-63 | A web source is an absolute `http` or `https` URL with a host name and no embedded credentials, one rule (`internal/weburl`) applied at `tided add`, at manifest load, in the built-in fetch and in the driver gate, so a source the keeper cannot check is neither kept nor dispatched; the path is normalised (dot segments removed, escapes of unreserved characters decoded) before the `robots.txt` check and before the request, and the `robots.txt` matcher compares normalised paths, so one path has one verdict however it is spelled | M2.9 | §5.5, `docs/design/driver-gate-and-robots-opt-out.md` §3.1 |
| R-64 | The default MCP server has no code path that opens a network connection or starts a process: `internal/mcpserver` imports no dialing package, held by a test. The server sends `instructions` in its `initialize` result and names a situation in every tool description, so an attached agent knows which tool to call when; all of that text says what to do | M2.11 | `docs/design/agent-attach.md` §3.1, §3.2; DR-012 |
| R-65 | `tided mcp -fetch` adds one tool, `tided_fetch(url, start, max_bytes)`: one URL per call, requested with GET, with no argument for a method, a header, a body or a driver, behind the `robots.txt` gate, per-origin pacing, the SSRF guard and `bytes_per_fetch`; it is bounded per harness per UTC day (`-fetch-per-day`), answers a repeat call from a reserved scratch project within `-fetch-ttl`, and with `-fetch-allow` requests only the named hosts, redirects included; with `-fetch-driver` the operator names the one browser every page is read with, and no HTTP fetch goes first. The answer is DR-008 delimited with a typed `fetch` object, and every string a page or its server wrote stays inside a fence | M2.11 | `docs/design/agent-attach.md` §3.3, §3.4, §3.9; DR-012 |
| R-66 | `tided mcp -default-project P` names the project to serve where no manifest is found: after `-project` and the manifest, before the directory name, so one user-level registration serves every working directory | M2.11 | `docs/design/agent-attach.md` §3.5 |
| R-67 | `tided agent install`, `uninstall` and `status` register the server, the shipped skills and an optional Claude Code hook with Claude Code, Codex and Antigravity at user or project scope. Every write prints its diff first, changes TIDED's own entry and no other byte, keeps the file as it was beside it, and leaves a file it does not understand alone; `-dry-run` and a second run change nothing. `tided agent rules` prints or writes the instruction-file block. `tided agent hook` answers a blocked plain `curl` or `wget` GET with the one call to make, makes no request and always exits 0 | M2.11 | `docs/design/agent-attach.md` §3.6 to §3.8; DR-012 |
| R-68 | An agent is named as supported in the user guide when a run record of `harness/agents.py` exists for it: the same task set in two arms, the agent as it comes and the agent after the documented setup, with the columns right, blocked pages right, called TIDED, stamped and tokens. The harness itself is checked with no model by `agents.py --selftest` | M2.12 | `docs/design/agent-proof.md` |

### A.6 Install, packaging, lifecycle

| R | Requirement | Phase | Design |
|---|---|---|---|
| R-22 | `brew install tided-io/tided/tided` installs a Developer ID signed, notarized CLI from our own tap, as a cask | M3 | §5.4 |
| R-23 | `install.sh` resolves the newest release, verifies the checksum, shows what it will do before doing it, and installs the same binary | M3 | §5.3 |
| R-24 | `tided install` registers a per-user launchd agent; `tided uninstall` removes the agent, the socket and the link and leaves the store unless `--purge` | M3 | §5.6 |
| R-25 | On a fresh macOS VM with no developer tools, install leaves a running daemon and a working `tided status` with no Gatekeeper warning | M3 | §5.3 |
| R-26 | The daemon, CLI and MCP build with `CGO_ENABLED=0` for `darwin/arm64`, `linux/amd64` and `windows/amd64` | M0 | §5.1 |
| R-27 | No step of install or operation needs root | M3 | §5.6 |

### A.7 Reference harness

| R | Requirement | Phase | Design |
|---|---|---|---|
| R-31 | The repository holds a reference harness: a local-model loop in a read-only form and a build form, a task set with known answers about this repository, and the fixture the build task runs against; Python, no dependency beyond an OpenAI-compatible chat server | M0 | §0, §4, `harness/` |
| R-32 | Every tool result the harness feeds the model is cut to a stated size; a malformed tool call is answered with an error and counted; a run ends on an answer without a tool call or at `--max-steps` | M0 | `harness/README.md` |
| R-33 | Every figure quoted for the harness has a summary row behind it with the date, the model, the server and the machine; the rows live in `harness/README.md` | M0 | §9 |
| R-34 | At M1 the read-only form runs against this repository through `tided mcp` with the same task set, and its rows sit beside the direct-tree rows | M1 | §7, §9 |
| R-35 | The repository holds a use-case test (`harness/usecases/`): tasks drawn from the use cases TIDED serves (security indicators, dependency releases, a neighbour's releases, a preprint feed, a price or a reading), each with a public source and a rule that reads the true answer from that source at run time; three arms (model alone, raw live fetch, TIDED's bounded read); per arm the correct, abstained, confidently-stale, tokens, bytes-fetched and seconds columns, defined in `harness/usecases/README.md` | M0 | §1, §9 |
| R-36 | At M1 the `tided` arm of the use-case test runs through `tided mcp` with each task's source declared as a module; it is correct on no fewer tasks than the raw-fetch arm, and its cost does not grow with the source: its most expensive task costs no more than twice its cheapest in tokens, on sources where raw fetch spreads more than ten to one; the rows recorded beside the other arms. (Set as "one tenth of raw fetch's mean" on 2026-11-10 morning before any row existed; rewritten the same day from the first rows, which showed a fixed floor of about 1 300 tokens for tool schemas and prompt that no read removes, and a ceiling the read does remove) | M1 | §6.4, §9 |
| R-37 | The reference harness is a unit an outside orchestrator can run without wiring: one command, the project's manifest as its only configuration, the budget ceilings read from the manifest and from nothing the model can write; the harness can report but never raise a ceiling | M1 | §6.4 |
| R-38 | A module may name a credential for its source (a header or a query parameter) whose value comes from an environment variable at fetch time; the value is never written to the manifest, the store, a log or an envelope. Needed by any keyed API source | M2 | §6.1 |
| R-39 | *(Moved out of open core under DR-003)* Multi-rung desk orchestration and multi-agent checker ladders live in external orchestrators consuming `tided mcp` and `tided features` | external | DR-003 |
| R-40 | *(Moved out of open core under DR-003)* Trajectory and tuning-set capture lives in external orchestrators; TIDED itself trains nothing and keeps exact bounded source records on disk | external | DR-003 |
| R-41 | A declared news source retains bounded publisher items, article revisions and raw evidence; incomplete refreshes preserve the last successful snapshot and expose failure/retry state. CLI and MCP serve exact bounded reads. Verified 2026-11-18 by `hack/acceptance/news.sh`. | M2.4 | [News reference module](design/news-reference-module.md) |

### A.8 Modular crawler core and policy export

| R | Requirement | Phase | Design |
|---|---|---|---|
| R-42 | Structural HTML5 extraction (`shape = "components"`, `parsers = [...]`, and offline `tided parse`) emits deterministic `tided.page-components/v1` JSON with exact `[byte_start, byte_end)` source spans, inline phrase recovery, form-independent controls with mandatory value redaction, explicit frame gaps, non-executing static JS lexical syntax, and honest per-dimension `coverage` (`complete`, `partial`, `unsupported`, `unavailable`, `not_requested`). | M2.5 | [Page components](design/page-components.md), [DR-006](decisions/DR-006-structural-capture-and-policy-export.md) |
| R-43 | HTTP(S) modules may select an operator-installed external `fetch-worker` driver via a strict slug (`driver = "<slug>"`, resolved fail-closed via `$TIDED_DRIVER_<UPPER_SLUG>` or `tided-driver-<slug>` on `PATH`, never repository paths) and a bounded JS settle wait (`render_wait`, `0s`..`60s`) inside the isolated worker subprocess. | M2.6 | [Crawler core modes](design/crawler-core-modes.md), [Pluggable drivers](design/pluggable-drivers.md), [DR-006](decisions/DR-006-structural-capture-and-policy-export.md) |
| R-44 | HTTP(S) modules support `capture` (`snapshot`, `package`, `screenshot`) and opt-in `tools` (`redirect_trace`, `screenshot`): `package` atomically stores `index` (`tided.capture-package/v1`), `raw.html`, `components.json`, `links.txt`, optional `redirects.json` (sorted `set_cookie_names` only; cookie values stripped), and optional `screenshot.png`, with deterministic wall-clock-free hashing and safe default `index` reads over CLI and MCP. | M2.6 | [Crawler core modes](design/crawler-core-modes.md), [DR-006](decisions/DR-006-structural-capture-and-policy-export.md) |
| R-45 | `tided features` exports deterministic JSONL feature rows (`id`, `circumstances`, exact string-encoded integer `params`) from stored modules, encoding every unobserved, `not_requested`, `unsupported`, or disabled-tool dimension strictly as JSON `null` (never `"0"`) and supporting `-graph <path>` projection to a target `graphula/v1` graph's declared inputs. | M2.7 | [Formula policy gates](design/formula-policy-gates.md), [DR-006](decisions/DR-006-structural-capture-and-policy-export.md) |
| R-46 | `tided gate -graph <path>` optionally evaluates exported module feature rows through an operator-installed external `graphula` binary (`-bin`, `$TIDED_GRAPHULA_BIN`, or `graphula` on `PATH`) inside a stripped-environment, temp-workdir, bounded-pipe subprocess with zero compile-time policy-engine dependency, failing closed (`errored: graphula binary not installed`) when absent. | M2.7 | [Formula policy gates](design/formula-policy-gates.md), [DR-006](decisions/DR-006-structural-capture-and-policy-export.md) |
| R-47 | `tided discover -mode surface` politely probes a seed URL or origin inside an isolated subprocess (`robots.txt` `Sitemap:` expansion, HTML `<link rel="alternate">` / `canonical` / `next`, optional well-known manifests, `redirect_trace`, and `pagecomp` thin-SPA diagnosis) and emits deterministic `tided.discovery/v1` JSON plus optional reviewable `-emit-toml` module proposals without mutating disk config. | M2.8 | [Discovery](design/discovery.md), [DR-003](decisions/DR-003-open-source-scope-and-contracts.md) |
| R-48 | `tided discover -mode relocate` recovers ranked relocation candidates with verifiable evidence on `404`/`410`, permanent `301`/`308` redirects, or link-count collapse by inspecting redirect chains, parent path indexes, and sitemaps using deterministic similarity scoring, failing closed as proposals without mutating `tided.toml`. | M2.8 | [Discovery](design/discovery.md) |
| R-49 | `tided discover -mode dig` performs goal-directed bounded multi-hop descent under explicit `-max-depth`, `-max-pages`, `-max-bytes`, `-timeout`, `-same-origin` / `-allow-host`, and `robots.txt` ceilings, prioritizing pagination, `<main>`/`<article>` index tables, and matching primary artifacts over boilerplate chrome while surfacing non-executing static JS endpoint `api_hints[]` and explicit `escalation_hints[]` / `limits_hit[]`. | M2.8 | [Discovery](design/discovery.md), [Page components](design/page-components.md) |
| R-50 | Discovery supports the same fail-closed external driver slug contract (`-driver <slug>` via `$TIDED_DRIVER_<UPPER_SLUG>` or `tided-driver-<slug>` on `PATH`, stripped environment, empty temp dir) emitting `tided.discovery/v1`, and exports honest 3-valued discovery signals for deterministic `tided gate` escalation policies. | M2.8 | [Discovery](design/discovery.md), [Pluggable drivers](design/pluggable-drivers.md), [DR-006](decisions/DR-006-structural-capture-and-policy-export.md) |
| R-51 | `tided discover -query <q> -search brave\|google\|searxng\|<slug>` performs optional BYOK ephemeral seed-URL discovery (`tided.search/v1`, `-search-limit`, `-search-only`) over official JSON APIs, self-hosted SearXNG, or isolated external `tided-search-<slug>` adapters without scraping search HTML, retaining third-party snippets, leaking credentials into `discover-worker`, or admitting link-local/metadata/SSRF targets. | M2.8 | [Discovery](design/discovery.md), [DR-003](decisions/DR-003-open-source-scope-and-contracts.md) |

### A.8a Requirements under review (draft DR-007 through DR-009)

Each row is built except for what it names as open. The review of the three records can still change
them.

| R | Requirement | Phase | Design |
|---|---|---|---|
| R-52 | Read envelopes separate `fresh_as_of` (keeper verification) from the optional `source_as_of` + `source_as_of_basis` (publisher-declared time; omitted when unknown or an echo of the clock). A stored version keeps its own publisher date beside its immutable `captured_at`; `tided versions -json` and `tided_versions` list both. Open: multi-path summaries with honest spans (`path-max`, `source_as_of_oldest`, `paths_undated`) that never project one page's date onto another; a module of several pages has no `source_as_of` until then. | M2, open in part | [DR-007](decisions/DR-007-freshness-model-and-policy-gates.md) |
| R-53 | Fetch workers classify every attempt into typed outcomes (`fetched`, `unchanged`, `incomplete`, `failed_retryable`, `failed_permanent`, `failed_config`), a `404` or `410` of a module leaves a proposed new address (`relocation_hint`), and `silent` is exposed distinctly from `stale`. Open: bounded per-module `health` state (reusing `RobotsReport.Outcome`), and a `404` that turns `failed_permanent` only after the recovery found nothing. | M2, open in part | [DR-007](decisions/DR-007-freshness-model-and-policy-gates.md) |
| R-54 | Optional `[module.freshness]` active windows compile to a compact non-negative 63-bit packed mask (8 option flags selecting resolution and opt-in behaviors, 7 weekday bits, 48 time slots) independent of polling `schedule` (down to `1s`), pause origin polls when closed unless an explicit `background_refresh` cadence is configured, count `fresh` / `stale_held` / `missing` in active time, and export deterministic features (`null` for unobserved) across first-catchup, time-based, event-based, and background-refresh triggers for optional `tided gate` (`graphula/v1`) evaluation. Open: a trigger of its own for a forced fetch; an ordered fallback to another source (`allow_fallback_mirror`) and a policy named in the manifest (`policy_graph`). Both of these keys are accepted and do nothing. | M2, open in part | [DR-007](decisions/DR-007-freshness-model-and-policy-gates.md) |
| R-55 | Event-based freshness and corridor change detection (local `sitemap.xml`, feeds, hub link diffs, HTTP headers, and `tided invalidate` for an event from outside) invalidate a module via causal `invalidated_at`, `invalidated_by`, and monotonic `event_seq` without overwriting `fresh_as_of`, treating it as event-stale whenever `invalidated_at > fresh_as_of` until it is verified again. Open: detectors that the daemon runs by itself, and a subgraph that invalidates single pages of a module. | M2, open in part | [DR-007](decisions/DR-007-freshness-model-and-policy-gates.md) |
| R-56 | MCP read and diff responses enforce three-layer defence in depth: (1) `framing = "delimited"` separating keeper-authored metadata from collision-safe nonce-fenced untrusted bytes with visible ASCII escaping (`neutralized`, `content_altered`, unaltered `sha256`, CLI `framing = "none"` default), (2) optional per-module constrained `exposure = "structured"` serving only deterministically extracted fields/tables/links while withholding raw prose over MCP, and (3) strictly read-only default `tided mcp` separated from sandboxed proposal-only discovery. | M2 | [DR-008](decisions/DR-008-untrusted-content-mcp-envelope.md) |
| R-57 | Format extraction beside HTML5 sits behind a file-agnostic Go `Reader` interface (`internal/reader`) shipping zero-dependency stdlib readers (`csv`, `json-select`) in core and fail-closed isolated external `tided-reader-<slug>` subprocess plugins (`pdf`, `docx` and `xlsx` in `tided-io/tided-plugins`), storing canonical extracted text as `index` (optional `keep_raw`) without overwriting prior good versions on reader errors. Open: what a reader left out (`truncated`, `coverage`) stays with the version. | M2, open in part | [DR-009](decisions/DR-009-file-agnostic-readers-and-open-ecosystem.md) |
| R-58 | Module version storage supports a shared content-addressed `blobs/<sha256>` pool with deterministic pure-content `content_root_sha256` Merkle commitments and crash-safe mark-and-sweep GC (backward-compatible with legacy per-version `blobs/`), exposing bounded `tided_versions`, `version` / `as_of` historical reads, stdlib `tided_diff`, and deterministic per-module `removals.jsonl` (`tided_removals`) for structured shapes. | M2 | [DR-009](decisions/DR-009-file-agnostic-readers-and-open-ecosystem.md) |

### A.9 Standing, every phase

| R | Requirement | Phase | Design |
|---|---|---|---|
| R-28 | Open core never meters per page or per query (budgets enforce local safety only) | all | DR-003 |
| R-29 | The engine is complete for one person on one Mac with no account and no network beyond the sources | all | DR-003 |
| R-30 | Everything in this repository is written here from public sources with a URL per claim or from TIDED's own fetches | all | DR-001 |

## B. Facts the rows rest on

Each fact was read at the source on the date given. A row above that depends on one of these says so
in its design section.

### B.1 Homebrew

Read 2026-11-08: <https://docs.brew.sh/Package-Acceptance-Policy>,
<https://docs.brew.sh/Acceptable-Formulae>, <https://docs.brew.sh/How-to-Create-and-Maintain-a-Tap>,
<https://docs.brew.sh/Cask-Cookbook>.

| Fact | Quoted |
|---|---|
| homebrew-core notability, standard | "at least 30 forks, 30 watchers or 75 stars" |
| homebrew-core notability, self-submitted | "at least 90 forks, 90 watchers or 225 stars for a self-submission by the repository owner or by a commit author whose email address is at the package's homepage, url or head domain" |
| homebrew-core, repository age | "A code repository less than 30 days old is normally not eligible" |
| homebrew-core, binaries | a formula "must either build from source or install portable, platform-independent output such as Java bytecode"; "Proprietary or platform-specific binary-only software belongs in a cask" |
| third-party tap | software that does not meet the official criteria "can generally be maintained in a third-party tap"; no notability requirement is stated |
| tap naming and install | "we recommend that the repository's name start with `homebrew-`"; `brew install user/repository/formula` adds the tap itself |
| casks in a tap | "Casks can be included in taps with formulae, or in a tap with just casks. Place any cask files you wish to make available in a `Casks` directory at the top level of your tap" |
| cask `binary` stanza | "Relative path to a Binary that should be linked into the `$(brew --prefix)/bin` folder on installation" |

Consequence for R-22: our own tap, the CLI as a cask, from day one. homebrew-core is optional and
later, once the public repository has the age and the stars; it is never a gate for a release.

### B.2 Signing and notarization (macOS 26, local tools, 2026-11-08)

| Fact | Checked |
|---|---|
| `codesign` takes `-o runtime` (hardened runtime) and `--timestamp` | `man codesign` |
| `xcrun notarytool submit` takes an archive (`<file-path>`: "Path to the archive") | `notarytool submit --help` |
| `xcrun stapler staple` supports "UDIF disk images, code-signed executable bundles, and signed "flat" installer packages" | `stapler staple --help` |
| a bare executable therefore carries no stapled ticket; Gatekeeper checks the ticket online on first run | inferred from the line above; confirmed or refuted on the M3 fresh VM |
| whether a brew or curl download carries `com.apple.quarantine` | not checked; recorded at M3 with `xattr -p com.apple.quarantine` |

### B.3 launchd (macOS 26, 2026-11-08)

| Fact | Checked |
|---|---|
| per-user services live in the `gui/<uid>` domain; `launchctl bootstrap` loads, `bootout` unloads | `man launchctl` |
| agents are read from `$HOME/Library/LaunchAgents` | the directory on the development machine |

### B.4 MCP (2026-11-08)

Read: <https://modelcontextprotocol.io/specification/2025-06-18/server/resources>,
<https://github.com/modelcontextprotocol/go-sdk>.

| Fact | Quoted or checked |
|---|---|
| read request and result | `{"method": "resources/read", "params": {"uri": "..."}}` → `{"result": {"contents": [{"uri": "...", "mimeType": "...", "text": "..."}]}}`; binary content uses `blob` |
| subscriptions | "The protocol supports optional subscriptions to resource changes"; capability `resources.subscribe`; `notifications/resources/updated` with `params.uri` |
| freshness fields | none on `contents[]`; resource definitions carry `annotations` with `audience`, `priority`, `lastModified` |
| Go SDK | module `github.com/modelcontextprotocol/go-sdk`; About text: "The official Go SDK for Model Context Protocol servers and clients. Maintained in collaboration with Google."; versions through v1.7.x (`go list -m -versions`) |

### B.5 Browsers (2026-11-08)

Read: <https://github.com/chromedp/chromedp>. "Package chromedp drives browsers that speak the
Chrome DevTools Protocol from Go. It needs no external driver"; "It starts a browser and talks to it
through a pipe". No download step is described; the FAQ refers to "the Chrome child processes that
it started". Consequence for R-20: a Chrome on the machine is a precondition the install records,
not something TIDED ships.

## C. Open

| Question | Decides | When |
|---|---|---|
| `.pkg` for the CLI so the ticket can be stapled, or online check only | maintainer | M3, after the fresh-VM run |
| Calibrating `tokens_estimate` per `mimeType` beyond `bytes/4` (`docs/findings-m0.md`) | maintainer | follow-up before M6 |
