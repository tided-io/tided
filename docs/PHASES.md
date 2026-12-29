# Phases

The YAML block is authoritative; the prose after it is a mirror for reading. One command per
phase proves it: `hack/acceptance/phases.json` maps each gate to the script whose exit 0 means
met. A gate that does not exist yet ships as an always-red skeleton so nothing is green by
accident.

Each phase is one thin end-to-end slice with a proving command, never a feature list, and names
the `docs/DESIGN.md` sections it rests on; a phase with no section behind it is not a phase yet.
`docs/REQUIREMENTS.md` rows point back here by phase.

Conventions, borrowed from k3sm: phases are `M<N>`, sub-phases `M<N>.<k>`; `.0` is a spike whose
findings are written back as `docs/findings-m<N>.md`, the middle numbers are deliverables, the
last is the gate that swaps the skeleton for the real acceptance script. Deliverable ids are
`M<N>.<k>-d<j>`, acceptance ids `M<N>.<k>-a<j>`. Status: ✅ done, 🟡 in progress, ⛔ blocked, ⬜ todo.
Nothing here carries a date until it is done.

```yaml
schema: phases/v1
current_phase: M3
updated: 2026-12-26
updated_by: veronaimars
phases:
  - id: M0
    title: Walking skeleton — add a site, keep it current, read it over MCP
    design: ["§3", "§4", "§6.2", "§6.3", "§6.5"]
    status: done
    depends_on: []
    subphases:
      - id: M0.0
        title: Spike — fetch, store, diff, serve, in one process, no polish
        status: done
        deliverables:
          - id: M0.0-d1
            done: true
            desc: docs/findings-m0.md records what the spike learned about storage shape, diff cost, the MCP read contract, and the token estimator's calibration per mimeType (R-16)
      - id: M0.1
        title: tided add / status / mcp end-to-end for one HTTP site
        status: done
        deliverables:
          - id: M0.1-d1
            done: true
            desc: "`tided add <url>` writes a module (source, schedule, shape) and starts the daemon if needed"
          - id: M0.1-d2
            done: true
            desc: the daemon fetches on schedule, stores page versions, and marks the module fresh or stale against its schedule
          - id: M0.1-d3
            done: true
            desc: "`tided status` prints each module with last fetch time and fresh/stale"
          - id: M0.1-d4
            done: true
            desc: "`tided mcp` serves resources/read for tided://<project>/<module>/<path> with the §6.2 envelope (fresh_as_of, changed_since, stale, bytes, tokens_estimate, truncated)"
        acceptance:
          - id: M0.1-a1
            met: true
            check: add a local fixture site → status shows fresh within one schedule tick → change a page → next tick status shows changed_since set → MCP read returns the new content with fresh_as_of after the change
            method: e2e
      - id: M0.2
        title: gate
        status: done
        deliverables:
          - id: M0.2-d1
            done: true
            desc: hack/acceptance/m0.sh replaces the skeleton; phases.json flips skeleton to false in the same change
  - id: M1
    title: Modules and the manifest
    design: ["§6.1", "§6.4"]
    status: done
    depends_on: [M0]
    subphases:
      - id: M1.1
        title: tided.toml per project; project chosen from the working directory
        status: done
        deliverables:
          - id: M1.1-d1
            done: true
            desc: a checked-in tided.toml declares a project's modules; a clone gets the same bundle
          - id: M1.1-d2
            done: true
            desc: "`tided mcp` started in a directory serves that project's modules; one daemon serves every project; a shared source is fetched once"
      - id: M1.2
        title: folder and feed modules
        status: done
        deliverables:
          - id: M1.2-d1
            done: true
            desc: a folder on disk is a module refreshed on change
          - id: M1.2-d2
            done: true
            desc: an RSS or Atom feed is a module refreshed on schedule
        acceptance:
          - id: M1.2-a1
            met: true
            check: two projects declare the same docs site; the daemon fetches it once per tick; each project's MCP read sees it; a folder change shows within its watch interval
            method: e2e
      - id: M1.3
        title: budget — ceilings from the manifest, enforced on every read
        status: done
        deliverables:
          - id: M1.3-d1
            done: true
            desc: "[budget] keys (bytes_per_fetch, bytes_per_read, tokens_per_read, tokens_per_day) read from tided.toml with the §6.1 defaults"
          - id: M1.3-d2
            done: true
            desc: a read over a ceiling returns the §6.2 envelope with content empty, truncated true and refused naming the ceiling; never an MCP error
          - id: M1.3-d3
            done: true
            desc: per-harness per-UTC-day counters persist in the store and reset at midnight
        acceptance:
          - id: M1.3-a1
            met: true
            check: a project with tokens_per_day 1000 serves reads until the counter passes 1000, then every read that day returns refused=tokens_per_day with empty content; the harness session stays up; at UTC midnight reads succeed again
            method: e2e
          - id: M1.3-a2
            met: true
            check: harness/toolcalls.py with tasks/tree.json and the sourced-facts rule, three runs, first against the tree directly and then through tided mcp with this repository as a folder module; both summary rows recorded in harness/README.md with model, server and machine; the MCP run solves no fewer tasks than the direct run
            method: e2e
          - id: M1.3-a3
            met: true
            check: harness/usecases.py with the alone, fetch and tided arms on the same model and machine, three runs, each task's source declared as a module in a manifest; the tided arm is correct on no fewer tasks than the fetch arm, and its most expensive task costs no more than twice its cheapest in tokens where the fetch arm spreads more than ten to one; the summary rows recorded in harness/usecases/README.md (R-35, R-36)
            method: e2e
      - id: M1.4
        title: gate
        status: done
  - id: M2
    title: Fetch isolation and politeness
    design: ["§3", "§5.2", "§5.5", "docs/design/m2-fetch-isolation.md"]
    status: done
    depends_on: [M1]
    subphases:
      - id: M2.0
        title: Spike — fetcher process boundary and render tier
        status: done
        deliverables:
          - id: M2.0-d1
            done: true
            desc: docs/findings-m2.md records process-isolation design (self-reexec fetch-worker, stripped env, temp workdir), HTML5 boilerplate stripping, and no-CGO headless render tier
      - id: M2.1
        title: sandboxed fetcher, robots, per-host rate limits, change detection
        status: done
        deliverables:
          - id: M2.1-d1
            done: true
            desc: all network fetches (standard HTTP shapes, rendered shapes, news-worker, upkeep-worker, discover-worker) run in isolated child processes with stripped environments, canonical TIDED/0.1 (+https://tided.io/bot) User-Agent, R-38 env-var auth headers, corporate-root TLS CA loading, and no store access
          - id: M2.1-d2
            done: true
            desc: robots.txt honoured; per-host concurrency (`max_concurrent`) and interval (`host_interval`) enforced; User-Agent `TIDED/0.1 (+https://tided.io/bot)` names the project; `shape = "pages"` link-walk added
          - id: M2.1-d3
            done: true
            desc: change detection by content hash after HTML5 boilerplate stripping (`<!-- -->`, script/style/noscript/svg/head/nav/footer/template, and an aside that stands beside the page); unchanged pages cost no new version
          - id: M2.1-d4
            done: true
            desc: render tier (`render = true`, local Chrome/Chromium `--dump-dom`) selectable per module, failing closed with `errored: no browser` when absent
        acceptance:
          - id: M2.1-a1
            met: true
            check: verified 2026-12-02 on macOS darwin/arm64 (Go 1.27) via `sh hack/ci.sh` (`hack/acceptance/m2.sh` printed `M2: met`: 20 pages in 0.95s with robots.txt + 50ms host_interval + UA TIDED/0.1 (+https://tided.io/bot), boilerplate-only edits added 0 versions, worker crash left daemon + store alive and marked module errored, render=true failed closed without browser and rendered with fixture) and `go test -count=1 -race -cover ./...` (10/10 packages PASS)
            method: e2e
      - id: M2.2
        title: gate
        status: done
        deliverables:
          - id: M2.2-d1
            done: true
            desc: hack/acceptance/m2.sh replaces the skeleton and phases.json flips M2 skeleton to false; host `sh hack/ci.sh` exited 0 on 2026-12-20 (`M2: met`) with R-38 env-var auth headers, automated corporate-root TLS CA fixture, and isolated `news-worker`/`upkeep-worker` subprocesses all verified.
      - id: M2.3
        title: Bounded local reference upkeep bridge
        design: ["docs/design/reference-upkeep.md"]
        status: done
        deliverables:
          - id: M2.3-d1
            done: true
            desc: Explicit source bindings, bounded article capture, persistent schedules and local status; Oakfall applies notes separately
        acceptance:
          - id: M2.3-a1
            met: true
            method: e2e
            check: hack/acceptance/upkeep.sh proves capture, unchanged/versioned content, failures, scope, pause and scheduled restart against fixtures
      - id: M2.4
        title: Bounded news reference modules
        design: ["docs/design/news-reference-module.md"]
        status: done
        deliverables:
          - id: M2.4-d1
            done: true
            desc: Scheduled news sources retain bounded article evidence and revisions through the keeper and exact CLI/MCP reads
        acceptance:
          - id: M2.4-a1
            met: true
            method: e2e
            check: hack/acceptance/news.sh proves feed/article acquisition, unchanged and revised content, failures, scope, retention and bounded CLI/MCP reads against fixtures
      - id: M2.5
        title: Structural HTML5 page-component extraction
        design: ["docs/design/page-components.md", "docs/decisions/DR-006-structural-capture-and-policy-export.md"]
        status: done
        deliverables:
          - id: M2.5-d1
            done: true
            desc: "`internal/pagecomp`, `shape = \"components\"`, `parsers = [...]`, and offline `tided parse` emit deterministic `tided.page-components/v1` JSON with exact byte spans, redacted controls, explicit frame gaps, non-executing static JS syntax, and honest per-dimension coverage (R-42)"
        acceptance:
          - id: M2.5-a1
            met: true
            method: e2e
            check: verified 2026-12-04 via `sh hack/ci.sh` (`hack/acceptance/page_components.sh` PASS: offline `tided parse`, filtered `parsers`, password value redaction, conditional GET 304 zero-churn, revision bump, and bounded MCP reads)
      - id: M2.6
        title: Modular crawler core modes
        design: ["docs/design/crawler-core-modes.md", "docs/design/pluggable-drivers.md", "docs/decisions/DR-006-structural-capture-and-policy-export.md"]
        status: done
        deliverables:
          - id: M2.6-d1
            done: true
            desc: "Manifest-selected `driver`, bounded `render_wait`, `capture` (`snapshot` | `package` | `screenshot`), and opt-in `tools` (`redirect_trace`, `screenshot`) over the isolated `fetch-worker` subprocess with sorted cookie-name-only redirect traces and atomic `tided.capture-package/v1` bundles (R-43, R-44)"
        acceptance:
          - id: M2.6-a1
            met: true
            method: e2e
            check: verified 2026-12-04 via `sh hack/ci.sh` (`hack/acceptance/crawler_core_modes.sh` PASS: `package` bundle with `redirect_trace` + `screenshot` + `render_wait`, fail-closed external `driver`, safe default `index` reads, and bounded MCP reads)
      - id: M2.7
        title: Decoupled formula-gate feature export and optional runner
        design: ["docs/design/formula-policy-gates.md", "docs/decisions/DR-006-structural-capture-and-policy-export.md"]
        status: done
        deliverables:
          - id: M2.7-d1
            done: true
            desc: "`tided features [-graph PATH]` exports deterministic JSONL feature rows with exact integer strings and explicit JSON `null` for unobserved, `not_requested`, `unsupported`, or disabled-tool dimensions (R-45)"
          - id: M2.7-d2
            done: true
            desc: "`tided gate -graph PATH` invokes an operator-installed external `graphula` binary inside a stripped-env, temp-workdir, bounded-pipe subprocess with zero compile-time dependency, failing closed when absent, plus clean-room `examples/policy-gate/` reference graph (R-46)"
        acceptance:
          - id: M2.7-a1
            met: true
            method: e2e
            check: verified 2026-12-04 via `hack/acceptance/formula_gates.sh` (`formula_gates: real graphula e2e verified` and `formula_gates: PASS`) and `sh hack/ci.sh`
      - id: M2.8
        title: Bounded source discovery, relocation recovery, and goal-directed digging
        design: ["docs/design/discovery.md", "docs/design/page-components.md", "docs/design/pluggable-drivers.md"]
        status: done
        deliverables:
          - id: M2.8-d1
            done: true
            desc: "`tided discover` (`-mode surface`, `-mode relocate`, `-mode dig`) runs inside the isolated worker subprocess (`discover-worker`), emits canonical `tided.discovery/v1` JSON, reviewable `-emit-toml` proposals, and null-honest `-features` JSONL rows without mutating disk manifests, enforces `robots.txt` + depth/page/byte/origin caps, and supports fail-closed external `-driver <slug>` discovery drivers (R-47..R-50)"
        acceptance:
          - id: M2.8-a1
            met: true
            method: e2e
            check: verified 2026-12-15 via `sh hack/ci.sh` (`hack/acceptance/discovery.sh` PASS: JS-shell surface + RSS/sitemap discovery + live `-emit-toml` sync, 404 relocation recovery without manifest mutation + null-honest features, goal-directed bounded digging with robots/max-pages/artifact/static-JS `api_hints`, and fail-closed + isolated external discovery driver)
      - id: M2.9
        title: Keeper-side driver gate and operator-held robots opt-out
        design: ["§5.5", "docs/design/driver-gate-and-robots-opt-out.md", "docs/design/pluggable-drivers.md", "docs/decisions/DR-011-keeper-driver-gate-and-robots-opt-out.md"]
        status: done
        deliverables:
          - id: M2.9-d1
            done: true
            desc: "The keeper resolves the `robots.txt` verdict in a child of its own executable (`precheck`) and takes a per-origin pacing slot (`host_interval`, `max_concurrent`, `Crawl-delay`) for that check and for the dispatch before it starts any binary that is not its own worker: an external `tided-driver-<slug>` fetch driver or a worker replaced through `TIDED_WORKER_BIN`; external discovery drivers get the same gate per seed (R-59)"
          - id: M2.9-d2
            done: true
            desc: "`TIDED_ROBOTS_OPT_OUT` (exact host, `*.domain`, an IP literal, `*`) is the one operator-held off switch for `robots.txt`; each stored version fetched under it carries `robots_policy = \"operator_opt_out\"`, set by the keeper alone and reported by `tided status`, the read envelope, `tided versions`, `tided diff`, `tided removals`, `tided grep`, a one-shot `tided fetch` and the discovery report; an invalid value stops every fetch the list could apply to (R-60)"
          - id: M2.9-d3
            done: true
            desc: "One web address rule (`internal/weburl`) is applied at `tided add`, at manifest load, in the built-in fetch and in the driver gate; the path is normalised before the `robots.txt` check and before the request, and the driver receives the URL the keeper checked (R-63)"
        acceptance:
          - id: M2.9-a1
            met: true
            method: e2e
            check: verified 2026-12-25 via `sh hack/ci.sh` (`hack/acceptance/driver_gate.sh` PASS on a loopback site that disallows `/private/` with a recording fixture driver: the driver starts only for the allowed source; under the opt-out both drivers store the disallowed path with no `robots.txt` request and the mark shows in status and read; an invalid value fetches nothing; a manifest `robots` key is refused by name; a source the keeper cannot parse reaches neither a driver nor the store; every spelling of a disallowed path is refused before a request and an allowed spelling is fetched as the normalised path; a worker replaced through `TIDED_WORKER_BIN` is gated; a versioned read, the versions list, the diff and grep report the policy of the version they serve)
      - id: M2.10
        title: Typed fetch results and policy-gated one-shot escalation
        design: ["docs/design/typed-fetch-results.md", "docs/design/fetch-outcomes-source-health.md", "docs/design/pluggable-drivers.md"]
        status: done
        deliverables:
          - id: M2.10-d1
            done: true
            desc: "Every worker response carries `outcome`, `status`, `reason`, `retry_after_s` and `signals`; the keeper reads failures as a typed `*fetch.FetchError`; adaptive recipe escalation decides from the typed reason and the counted thin-shell signal in place of text and phrase matching; `tided fetch <url> -json` prints the typed result with `next` and `next_command` for failures too (R-61)"
          - id: M2.10-d2
            done: true
            desc: "`tided fetch <url> -auto` decides the next step with `examples/policy-gate/fetch-escalation.graphula.json` (through an installed `graphula` binary, a Go table held equal to the graph, or a `-graph` file), makes at most one browser fetch and one probe, paces its hops per origin, and records each hop (R-62)"
        acceptance:
          - id: M2.10-a1
            met: true
            method: e2e
            check: verified 2026-12-25 via `sh hack/ci.sh` (`hack/acceptance/fetch_outcomes.sh` PASS on a loopback site with a recording fixture browser driver: a page, a `403`, a `429` with `Retry-After`, a `404`, a `503`, a script-only shell, a PDF and a robots refusal each carry the expected outcome, reason, status and next step; under `-auto` the shell is rendered by one driver start, a clean page, a `404`, a `429` and a robots refusal cost one request and no driver start, a `403` gets one browser attempt and is then reported as refused with the sitemap the probe found, and with no browser the probe runs once)
      - id: M2.11
        title: "Agent attachment: routing text, opt-in MCP fetch and the installer"
        design: ["docs/design/agent-attach.md", "docs/decisions/DR-012-opt-in-mcp-fetch-and-agent-attachment.md"]
        status: done
        deliverables:
          - id: M2.11-d1
            done: true
            desc: "The MCP server sends `instructions` and names a situation in every tool description; the default server keeps no network path, held by an import test on `internal/mcpserver` (R-64)"
          - id: M2.11-d2
            done: true
            desc: "`tided mcp -fetch` adds `tided_fetch(url, start, max_bytes)`: one bounded, typed GET per call behind the `robots.txt` gate and per-origin pacing, a per-harness daily ceiling, a reserved scratch project that answers repeat calls, and `-fetch-allow` holding the request and every redirect to named hosts (R-65)"
          - id: M2.11-d3
            done: true
            desc: "`tided mcp -default-project P` names the project where no manifest is found, so one user-level registration serves every directory (R-66)"
          - id: M2.11-d4
            done: true
            desc: "The `tided-fetch` skill ships beside `tided-discover`, both embedded in the binary; `tided agent install|uninstall|status` registers the server, skills and an optional hook with Claude Code, Codex and Antigravity, changing TIDED's own entries only, with a printed diff, a kept backup, `-dry-run` and an idempotent second run; `tided agent rules` and `tided agent hook` (R-67)"
        acceptance:
          - id: M2.11-a1
            met: true
            method: e2e
            check: verified 2026-12-26 via `sh hack/acceptance/agent_attach.sh` (PASS on a loopback site and temporary homes: the default server lists six tools and names the command to run; with `-fetch` a page is fetched once, a repeat and a continued read cost no request, a disallowed path is refused with no request for it, a host outside `-fetch-allow` and a redirect that leaves it are refused, and the daily ceiling holds; an install dry run leaves the tree byte-identical, an install keeps a neighbouring entry's bytes and a backup, the registration it wrote starts a working server, a second run writes nothing and `uninstall` restores the earlier bytes; a user-level Claude Code registration goes through the `claude` command; the rules block is written once; the hook answers a failed `curl` and stays silent for a command that worked or carried a credential)
      - id: M2.12
        title: "Agent proof: two arms, one task set, a row per agent"
        design: ["docs/design/agent-proof.md"]
        status: done
        deliverables:
          - id: M2.12-d1
            done: true
            desc: "`harness/agents.py` drives Claude Code (`claude -p`), Codex (`codex exec`) and a local OpenAI-compatible model over eight tasks in two arms, `alone` and `tided`, on a loopback site whose facts are drawn per run and two live pages whose truth is read at the start; columns and method in `harness/agents/README.md` (R-68)"
          - id: M2.12-d2
            done: true
            desc: "`agents.py --selftest` checks the parsers, the grading and both arms of the loop with a scripted stand-in for the model"
        acceptance:
          - id: M2.12-a1
            met: true
            method: e2e
            check: verified 2026-12-26 via `sh hack/acceptance/agent_proof.sh` (PASS with a browser and with `TIDED_BROWSER=none`: twelve scripted runs through the real site and the real `tided mcp -fetch` server; a plain GET follows the redirect and waits out the pause and cannot read the script shell or the browser-only page; the keeper reads the script shell when a browser is installed)
  - id: M3
    title: Install and packaging
    design: ["§5.3", "§5.4", "§5.6"]
    status: in_progress
    depends_on: [M2]
    subphases:
      - id: M3.1
        title: Homebrew tap with a cask, signed and notarized CLI, install script, launchd agent
        status: in_progress
        deliverables:
          - id: M3.1-d1
            done: false
            desc: "`brew install tided-io/tided/tided` installs the Developer ID signed, notarized CLI as a cask from our own tap (`packaging/homebrew/Casks/tided.rb` and `hack/release.sh` shipped; awaiting Developer ID signing/notarization + tap push)"
          - id: M3.1-d2
            done: true
            desc: "`tided install` registers a per-user launchd agent (gui/<uid>, no root) or Linux systemd user unit; `tided uninstall` removes the agent and leaves the store unless --purge"
          - id: M3.1-d3
            done: true
            desc: install.sh resolves the newest release, verifies SHA-256 checksums fail-closed, and prints its exact plan before acting (--dry-run verified)
        acceptance:
          - id: M3.1-a1
            met: false
            check: on a fresh macOS VM with no developer tools, both brew and the install script leave a running daemon and a working `tided status`; Gatekeeper shows no warning; `xattr -p com.apple.quarantine` and `spctl --assess --type execute` results are recorded in docs/findings-m3.md
            method: manual
      - id: M3.2
        title: gate
        status: todo
  - id: M5
    title: Open module registry and pluggable driver spec — publish and add by name
    design: ["docs/design/pluggable-drivers.md"]
    status: todo
    depends_on: [M2]
  - id: M6
    title: Public launch — Apache-2.0 licence, docs site, CHANGELOG, release engineering, graduation bar
    status: todo
    depends_on: [M3, M5]
```

## Prose mirror

### M0 — Walking skeleton ✅
The smallest thing that is TIDED and not a crawler demo: a module declared with one command, kept
current by a daemon, read by an agent over MCP with `fresh_as_of` and `changed_since` on the
response. Hard cut: no manifest, no sandbox, no app. One HTTP site, one schedule, one read.

### M1 — Modules and the manifest ✅
The project model. A module is a source with a schedule and a shape; a project is a checked-in
bundle; the daemon is one per machine and dedupes fetches across projects. This is the phase that
makes "a teammate clones the repo and has the same grounding" true. It also brings the budget: the
ceilings live in the manifest and a refusal is a normal read result, so a harness never falls over
because its grounding got expensive (design §6.4). The reference harness (`harness/`) is the
witness: the same twelve questions, first straight off the tree and then through `tided mcp`, and the
rows side by side.

### M2 — Fetch isolation and politeness ✅
All network fetches (`page`, `pages`, `raw`, `feed`, `json`, `links`, `components`, `news`, `upkeep`, and `discover`) run inside isolated child worker processes (`fetch-worker`, `news-worker`, `upkeep-worker`, `discover-worker`) with stripped environments, dial-time SSRF protection, corporate-root TLS CA loading (`SSL_CERT_FILE`/`SSL_CERT_DIR`), `R-38` env-var auth headers (stripped across cross-origin redirects), and canonical `TIDED/0.1 (+https://tided.io/bot)` User-Agent. Politeness, boilerplate-stripped hashing, headless rendering, `M2.3`–`M2.8`, `DR-007` local corridor watchers + `404` relocation hints, `DR-008` Layer 1/2 MCP envelopes, `DR-009` file-agnostic readers, and `DR-010` warm-pool scale engine all pass `sh hack/ci.sh`.

### M2.9 — Keeper-side driver gate and operator robots opt-out ✅
The keeper checks `robots.txt` in a child of its own executable and paces that check and the dispatch per origin before any external driver or replaced worker starts, so politeness holds for every driver (R-59). `TIDED_ROBOTS_OPT_OUT` is the one operator-held off switch for `robots.txt`; it is an environment variable only, and each stored version fetched under it is marked `robots_policy = "operator_opt_out"` on every read of that version (R-60). A web source is one rule applied wherever a source enters, and its path is normalised before the check and the request, so one path has one verdict (R-63). Proved by `hack/acceptance/driver_gate.sh`.

### M2.10 — Typed fetch results and policy-gated escalation ✅
A fetch now answers as data: `outcome`, `status`, `reason`, `retry_after_s`, `signals`, and for `tided fetch <url> -json` one `next` step, on failures as well as successes (R-61). `tided fetch <url> -auto` fetches over HTTP and lets the escalation policy choose the single next step (one browser fetch, one probe, or stop) from the shipped `graphula/v1` graph, a Go table held equal to it, or an operator graph (R-62). Proved by `hack/acceptance/fetch_outcomes.sh`.

### M2.11 — Agent attachment ✅
An attached agent is told when to use TIDED: the MCP server sends `instructions` and every tool description names its situation, and the default server keeps no network path (R-64). `tided mcp -fetch` is the operator's opt-in for one more tool, `tided_fetch`, a bounded and typed GET that answers repeat calls from a scratch project and can be held to named hosts (R-65). `-default-project` lets one user-level registration serve every directory (R-66). `tided agent install` registers the server, the `tided-fetch` and `tided-discover` skills and an optional Claude Code hook with Claude Code, Codex and Antigravity, changing its own entries only (R-67). Proved by `hack/acceptance/agent_attach.sh`.

### M2.12 — Agent proof ✅
`harness/agents.py` asks the question M2.11 leaves open: with TIDED installed, does an agent that needs a web page call it, and is the answer better? It drives Claude Code, Codex and a local model headless over eight tasks in two arms and prints one row per agent, model and arm (R-68). The harness is checked with no model by its self-test, the script of this gate; the rows are in `docs/user/local-models-and-agents.md`.

### M3 — Install and packaging 🟡
`tided install` / `tided uninstall` (per-user macOS `launchd` and Linux `systemd --user`), verified `install.sh`, `packaging/homebrew/Casks/tided.rb`, and `hack/release.sh` are shipped. Remaining gate before marking M3 done: Apple Developer ID signing/notarization, publishing `v0.1.0` to the Homebrew tap, and running the manual fresh-macOS-VM Gatekeeper check (`docs/findings-m3.md`).

### M5 & M6 — Open driver ecosystem, module registry, and public launch ⬜
Headings only until their predecessor's gate is green. Each gets a plan doc, a `.0` spike, and a
gate sub-phase when it opens. External UI clients and custom fetch drivers live outside this
repository and speak the documented contracts under
`docs/decisions/DR-003-open-source-scope-and-contracts.md`.
