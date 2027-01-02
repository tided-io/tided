<!-- markframe:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/hero.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/hero-light.svg"/><img src="./brand/readme/hero.svg" width="100%" alt="TIDED — Keep agent context fresh. Stop it from breaking."/></picture>
</p>

<p align="center">
  <a href="#visual-map"><picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/nav-visual-map.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/nav-visual-map-light.svg"/><img src="./brand/readme/nav-visual-map.svg" alt="Visual Map"/></picture></a>&nbsp;
  <a href="#build-and-quick-start"><picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/nav-quick-start.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/nav-quick-start-light.svg"/><img src="./brand/readme/nav-quick-start.svg" alt="Quick Start"/></picture></a>&nbsp;
  <a href="./docs/design/discovery.md"><picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/nav-discovery.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/nav-discovery-light.svg"/><img src="./brand/readme/nav-discovery.svg" alt="Discovery"/></picture></a>&nbsp;
  <a href="./docs/user/local-models-and-agents.md"><picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/nav-agents-skills.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/nav-agents-skills-light.svg"/><img src="./brand/readme/nav-agents-skills.svg" alt="Agents &amp; Skills"/></picture></a>&nbsp;
  <a href="./docs/user/extending.md"><picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/nav-extending.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/nav-extending-light.svg"/><img src="./brand/readme/nav-extending.svg" alt="Extending"/></picture></a>&nbsp;
  <a href="https://tided.io"><picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/nav-tided-io.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/nav-tided-io-light.svg"/><img src="./brand/readme/nav-tided-io.svg" alt="tided.io"/></picture></a>
</p>

<p align="center">
  <a href="./docs/DESIGN.md">
    <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/feature.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/feature-light.svg"/><img src="./brand/readme/feature.svg" width="100%" alt="Fresh context on your machine. Modular core underneath."/></picture>
  </a>
</p>

<p align="center">
  <a href="./docs/user/local-models-and-agents.md"><picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/card-quickstart.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/card-quickstart-light.svg"/><img src="./brand/readme/card-quickstart.svg" width="48.8%" alt="Agents, Skills &amp; Local HF"/></picture></a>&nbsp;
  <a href="./examples/crawler-core-template/README.md"><picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/card-template.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/card-template-light.svg"/><img src="./brand/readme/card-template.svg" width="48.8%" alt="Discovery &amp; Core Template"/></picture></a>
  <br/>
  <a href="./docs/user/grounded-small-models.md"><picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/card-grounding.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/card-grounding-light.svg"/><img src="./brand/readme/card-grounding.svg" width="48.8%" alt="Grounding Small Models"/></picture></a>&nbsp;
  <a href="./docs/PHASES.md"><picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/card-phases.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/card-phases-light.svg"/><img src="./brand/readme/card-phases.svg" width="48.8%" alt="Phases &amp; Local Gate"/></picture></a>
</p>

---
<!-- markframe:end -->

<!-- markframe:block:overview-prose:start -->
<a id="what-it-does"></a>
<p align="center">
  <a href="./docs/DESIGN.md">
    <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/prose-overview-prose.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/prose-overview-prose-light.svg"/><img src="./brand/readme/prose-overview-prose.svg" width="100%" alt="What TIDED Does -- Keep your agents' and pipelines' context fresh — without monolithic brittle scraping."/></picture>
  </a>
</p>

<details>
<summary>Copy text</summary>

### [§ 01 · What TIDED Does](./docs/DESIGN.md)

<sub>**METHODOLOGY**</sub>

**Keep your agents' and pipelines' context fresh — without monolithic brittle scraping.**

TIDED runs locally as a modular Go core (modes, HTML5 lenses, hop-0 304s, read-only MCP). Built-in polite discovery finds clean feeds behind thin JS portals and recovers broken 404 links so your context stays alive.

One static Go binary. Apache-2.0 open core with zero cloud account or per-page metering.

- **Fresh bounded context** — Serves stamped slices (sha256, fresh_as_of) over read-only MCP at &lt;2:1 token spread.
- **Modular core, not scraping** — Composes modes, HTML5 byte-span lenses, pluggable drivers, and Graphula gates.
- **Stops context from breaking** — Cracks thin JS shells to official RSS/sitemaps and recovers 404 moves without silent edits.
- **Shared local truth plane** — One tided.toml daemon keeps Claude Code, Codex, Antigravity & local HF aligned.

</details>
<!-- markframe:block:overview-prose:end -->

<!-- markframe:block:sec-visual-map:start -->
<a id="visual-map"></a>
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/section-sec-visual-map.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/section-sec-visual-map-light.svg"/><img src="./brand/readme/section-sec-visual-map.svg" width="100%" alt="01B -- Architecture &amp; Visual Flows"/></picture>
</p>
<!-- markframe:block:sec-visual-map:end -->

<!-- markframe:block:ecosystem-layers:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/diagram-ecosystem-layers.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/diagram-ecosystem-layers-light.svg"/><img src="./brand/readme/diagram-ecosystem-layers.svg" width="100%" alt="TIDED OPEN-SOURCE ECOSYSTEM (REPOS · CORE + PLUGINS · PEERS) -- OPEN SCHEMAS / CORE ENGINE / ISOLATED PLUGINS / PEERS &amp; AGENTS"/></picture>
</p>
<!-- markframe:block:ecosystem-layers:end -->

<!-- markframe:block:workflow-flow:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/diagram-workflow-flow.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/diagram-workflow-flow-light.svg"/><img src="./brand/readme/diagram-workflow-flow.svg" width="100%" alt="END-TO-END OPEN-CORE WORKFLOW -- DISCOVER → SYNC 304 → READERS → READ MCP"/></picture>
</p>
<!-- markframe:block:workflow-flow:end -->

<details>
<summary><strong>Discovery Flows (4 animated Space-Ocean SVGs)</strong> — Topic → Feed · Crack Thin SPA · Recover 404 · Bounded Dig</summary>

<p align="center">
  <a href="https://tided.io/open-source/#visual-map">
    <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/map/flow-topic.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/map/flow-topic-light.svg"/><img src="./brand/map/flow-topic.svg" width="100%" alt="TIDED Discovery Engine — Topic to Feed animated Space-Ocean flow map"/></picture>
  </a>
</p>

<p align="center">
  <a href="https://tided.io/open-source/#visual-map">
    <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/map/flow-spa.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/map/flow-spa-light.svg"/><img src="./brand/map/flow-spa.svg" width="100%" alt="TIDED Discovery Engine — Crack Thin SPA animated Space-Ocean flow map"/></picture>
  </a>
</p>

<p align="center">
  <a href="https://tided.io/open-source/#visual-map">
    <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/map/flow-relocate.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/map/flow-relocate-light.svg"/><img src="./brand/map/flow-relocate.svg" width="100%" alt="TIDED Discovery Engine — Recover 404 animated Space-Ocean flow map"/></picture>
  </a>
</p>

<p align="center">
  <a href="https://tided.io/open-source/#visual-map">
    <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/map/flow-dig.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/map/flow-dig-light.svg"/><img src="./brand/map/flow-dig.svg" width="100%" alt="TIDED Discovery Engine — Bounded Dig animated Space-Ocean flow map"/></picture>
  </a>
</p>

</details>

<p align="center">
  <sub>Explore the full inline interactive architecture directly at <a href="https://tided.io/open-source/#visual-map"><strong>tided.io/open-source</strong></a> · Sister repos: <a href="https://github.com/tided-io/tided-plugins"><code>tided-plugins</code></a>, <a href="https://github.com/tided-io/tided-browser"><code>tided-browser</code></a> &amp; <a href="https://github.com/tided-io/tided-spec"><code>tided-spec</code></a></sub>
</p>

<!-- markframe:block:capability-grid:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/list-capability-grid.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/list-capability-grid-light.svg"/><img src="./brand/readme/list-capability-grid.svg" width="100%" alt="Editorial list (6 items)"/></picture>
</p>

<details>
<summary>Copy list</summary>

- **BYOK Seed Search** — Brave, Google CSE, SearXNG, or custom tided-search adapters with SSRF filtering and zero stored snippets. (`tided.search/v1`)
- **Surface & Thin-SPA Radar** — Diagnoses blank JS shells, ranks seed-matching sitemaps, and verifies official RSS feeds and 304 validators. (`-mode surface`)
- **404 Relocation Recovery** — Inspects redirects, 404 body links, parent meta-refresh shims, and sitemaps without silently mutating disk. (`-mode relocate`)
- **Bounded Multi-Hop Dig** — Prioritizes pagination, main tables, and regex matches while cataloging PDF and ZIP leads without downloading. (`-mode dig`)
- **Atomic Probe + Graphula Gate** — Single-URL probe classifies robots.txt WAF HTML challenges and pipes null-honest rows into Graphula. (`-mode probe`)
- **Pluggable Browser & MCP Seams** — Snap Chrome, Playwright, or Rust/Zig CDP headless engines into tided-driver while MCP stays read-only. (`tided-driver`)

</details>
<!-- markframe:block:capability-grid:end -->

<!-- markframe:block:open-boundary:start -->
<p align="center">
  <a href="./docs/decisions/DR-003-open-source-scope-and-contracts.md">
    <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/callout-open-boundary.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/callout-open-boundary-light.svg"/><img src="./brand/readme/callout-open-boundary.svg" width="100%" alt="NOTE: Complete local open-source substrate — zero capability gates (DR-003)"/></picture>
  </a>
</p>
<!-- markframe:block:open-boundary:end -->

<!-- markframe:block:sec-quickstart:start -->
<a id="build-and-quick-start"></a>
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/section-sec-quickstart.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/section-sec-quickstart-light.svg"/><img src="./brand/readme/section-sec-quickstart.svg" width="100%" alt="02 -- Build &amp; Quick Start"/></picture>
</p>
<!-- markframe:block:sec-quickstart:end -->

<!-- markframe:block:quickstart-terminal:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/code-quickstart-terminal.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/code-quickstart-terminal-light.svg"/><img src="./brand/readme/code-quickstart-terminal.svg" width="100%" alt="SESSION 1 — VERIFIED LIVE ON GOVINFO &amp; HOUSE OLRC · EXPAND BELOW FOR RUNNABLE COMMANDS"/></picture>
</p>

<details>
<summary>Copy runnable commands</summary>

```bash
brew install tided-io/tided/tided   # or: go build -o ./tided ./cmd/tided
tided discover -mode surface -emit-toml https://www.govinfo.gov/app/collection/USCODE
tided discover -mode relocate https://uscode.house.gov/download/download.shtml
tided fetch https://example.com -driver cdp -full-page -screenshot-out full.png
tided recipe show && tided versions mymod && tided diff mymod && tided removals mymod
tided corridor check && tided install   # launchd / systemd user daemon + MCP subscribe
G=examples/policy-gate/discovery-escalation.graphula.json
tided discover -mode probe -features https://uscode.house.gov/download/download.shtml \
  | tided gate -input - -graph "$G" -output action
```

</details>
<!-- markframe:block:quickstart-terminal:end -->

<details>
<summary>Offline smoke check against this checkout (zero internet, no background daemon)</summary>

```sh
work=$(mktemp -d)
cp -R docs/decisions "$work/notes"
cat > "$work/tided.toml" <<'EOF'
[project]
name = "demo"

[[module]]
name = "decisions"
source = "./notes"
shape = "folder"
schedule = "10s"
EOF
(cd "$work" && TIDED_HOME="$work/store" "$OLDPWD/tided" sync -once)
(cd "$work" && TIDED_HOME="$work/store" "$OLDPWD/tided" status)
(cd "$work" && TIDED_HOME="$work/store" "$OLDPWD/tided" read decisions -max-bytes 200)
```

</details>

<!-- markframe:block:sec-agents:start -->
<a id="multi-agent-setup"></a>
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/section-sec-agents.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/section-sec-agents-light.svg"/><img src="./brand/readme/section-sec-agents.svg" width="100%" alt="03 -- One Skill &amp; Truth Plane Across Every Agent"/></picture>
</p>
<!-- markframe:block:sec-agents:end -->

<!-- markframe:block:agents-table:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/table-agents-table.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/table-agents-table-light.svg"/><img src="./brand/readme/table-agents-table.svg" width="100%" alt="TABLE 1 — PORTABLE AGENT &amp; LOCAL MODEL WIRING · SAME BINARY, SAME TIDED.TOML, ZERO DRIFT"/></picture>
</p>

<details>
<summary>Copy as Markdown</summary>

| Agent / Runtime | Attach With | Read Interface | Authority |
| :--- | :--- | :--- | ---: |
| `Claude Code` | `tided agent install claude` | `tided mcp (stdio)` | read-only MCP |
| `Codex` | `tided agent install codex` | `tided mcp (stdio)` | read-only MCP |
| `Antigravity` | `tided agent install antigravity` | `tided mcp (stdio)` | read-only MCP |
| `Local HF / Ollama` | `harness/toolcalls.py --mcp` | `OpenAI HTTP + MCP` | bounded 1.9k tok |

<sub>TABLE 1 — PORTABLE AGENT & LOCAL MODEL WIRING · SAME BINARY, SAME TIDED.TOML, ZERO DRIFT</sub>

</details>
<!-- markframe:block:agents-table:end -->

These commands arrived in `v0.1.0-rc.2`. An install of `v0.1.0-rc.1` does not have them and
needs an upgrade first.

```sh
tided agent install all -dry-run        # print every diff and command; change nothing
tided agent install all                 # Claude Code, Codex and Antigravity, for this user
tided agent install claude -fetch       # also offer the tided_fetch tool to the agent
tided fetch https://example.org/some/page -auto -json   # the same read from a shell
```

`tided agent install` registers the server and both skills
([`tided-discover`](skills/tided-discover/SKILL.md), [`tided-fetch`](skills/tided-fetch/SKILL.md))
with each agent. It changes only TIDED's own entries, prints the diff and keeps a backup, and
`tided agent uninstall all` takes them out again.

The server is read-only until you add `-fetch`. With it the agent gets one more tool,
`tided_fetch` with a `url`: the keeper reads `robots.txt`, paces the site, fetches the page and
answers with a typed result (`outcome`, `status`, `reason`) and the one `next` step. That gives an
agent whose plain request was refused somewhere to go that is not a second blind request. `-auto`
makes the HTTP fetch and, when the page is a script shell or empty, one fetch with a browser driver.

See [docs/user/local-models-and-agents.md](docs/user/local-models-and-agents.md) for the full Claude
Code, Codex, Antigravity, Ollama, `llama-server` and vLLM setup,
[docs/user/kept-sources.md](docs/user/kept-sources.md) for what a source can be told and asked later
(opening hours, CSV and JSON, versions, removals, the source's own date), and
[docs/user/extending.md](docs/user/extending.md) for the drivers, including the browser driver in
[`tided-browser`](https://github.com/tided-io/tided-browser).

<!-- markframe:block:arch-layers:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/diagram-arch-layers.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/diagram-arch-layers-light.svg"/><img src="./brand/readme/diagram-arch-layers.svg" width="100%" alt="TIDED · ISOLATED ARCHITECTURE STACK -- DISCOVER / ISOLATED KEEPER / READ &amp; POLICY"/></picture>
</p>
<!-- markframe:block:arch-layers:end -->

<!-- markframe:block:sec-memory:start -->
<a id="why-bounded-reads-beat-model-memory"></a>
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/section-sec-memory.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/section-sec-memory-light.svg"/><img src="./brand/readme/section-sec-memory.svg" width="100%" alt="04 -- Why Bounded Reads Beat Model Memory"/></picture>
</p>
<!-- markframe:block:sec-memory:end -->

<!-- markframe:block:memory-proof:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/table-memory-proof.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/table-memory-proof-light.svg"/><img src="./brand/readme/table-memory-proof.svg" width="100%" alt="TABLE 2 — LIVE EXTERNAL FACTS (QWEN3-30B-A3B CPU, 24 ROWS/ARM) · BOUNDED READS BEAT STALE MEMORY"/></picture>
</p>

<details>
<summary>Copy as Markdown</summary>

| Arm | What the model had | Correct | Stale Trust | Tokens / Task |
| :--- | :--- | ---: | ---: | ---: |
| `alone` | No tools (weights only) | `0/24` | `2/24` | `115` |
| `memory` | Dated stale note in context | `0/24` | `21/24` | `159` |
| `memfetch` | Stale note + raw fetch_url | `11/24` | `7/24` | `2,557` |
| `fetch` | Raw fetch_url (3 overflowed) | `18/24` | `0/24` | `5,334` |
| `TIDED` | **Bounded MCP + fresh_as_of (24/24)** | `21/24` | `0/24` | `1,932` |

<sub>TABLE 2 — LIVE EXTERNAL FACTS (QWEN3-30B-A3B CPU, 24 ROWS/ARM) · BOUNDED READS BEAT STALE MEMORY</sub>

</details>
<!-- markframe:block:memory-proof:end -->

<!-- markframe:block:grounding-tip:start -->
<p align="center">
  <a href="./docs/user/grounded-small-models.md">
    <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/callout-grounding-tip.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/callout-grounding-tip-light.svg"/><img src="./brand/readme/callout-grounding-tip.svg" width="100%" alt="TIP: Reproduce the stale-memory trap vs. TIDED on your own local model"/></picture>
  </a>
</p>
<!-- markframe:block:grounding-tip:end -->

<!-- markframe:block:sec-status:start -->
<a id="status"></a>
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/section-sec-status.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/section-sec-status-light.svg"/><img src="./brand/readme/section-sec-status.svg" width="100%" alt="05 -- Verified Status"/></picture>
</p>
<!-- markframe:block:sec-status:end -->

<!-- markframe:block:status-kpis:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/stats-status-kpis.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/stats-status-kpis-light.svg"/><img src="./brand/readme/stats-status-kpis.svg" width="100%" alt="VERIFIED LOCAL GATE -- Phases Met: M0–M2.12, Race Tests: 22 / 22, Static Targets: 3 OS, 10k Warm 304: 5.14 s"/></picture>
</p>
<!-- markframe:block:status-kpis:end -->

Verified 2027-01-01 via `sh hack/ci.sh` (`darwin/arm64`, Go 1.27, exit `0`): the acceptance gates `M0`–`M2.12` pass, and so do the `-race` tests of all 22 Go packages that have tests (25 packages in all). Scale verified 2026-12-20 via `sh hack/bench/scale.sh 10000 50 128` (`20.25s` cold / `5.14s` warm `304` at `77 MiB` RSS). M3, install and notarized packaging, is in progress and tracked in [docs/PHASES.md](docs/PHASES.md).

<!-- markframe:block:sec-layout:start -->
<a id="layout"></a>
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/section-sec-layout.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/section-sec-layout-light.svg"/><img src="./brand/readme/section-sec-layout.svg" width="100%" alt="06 -- Layout"/></picture>
</p>
<!-- markframe:block:sec-layout:end -->

<!-- markframe:block:layout-table:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/table-layout-table.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/table-layout-table-light.svg"/><img src="./brand/readme/table-layout-table.svg" width="100%" alt="TABLE 3 — CLEAN-ROOM REPOSITORY STRUCTURE · 25 GO PACKAGES + PORTABLE SKILLS &amp; GATES"/></picture>
</p>

<details>
<summary>Copy as Markdown</summary>

| Path | Role | Highlights |
| :--- | :--- | :--- |
| `cmd/ · internal/` | Static Go CLI, daemon & workers | `discover, search, pagecomp, fetch, mcp` |
| `skills/` | Portable open Agent Skills | `tided-discover & tided-fetch` |
| `examples/policy-gate/` | Graphula 3-valued graphs | `discovery-escalation & capture` |
| `examples/crawler-core-template/` | Runnable extension pack | `template-search & template-driver` |
| `docs/design/` | Subsystem wire contracts | `discovery, drivers, pagecomp, gates` |
| `docs/user/` | Operator & local-HF guides | `kept-sources, local-models, extending` |
| `harness/` | Zero-dep local proof loop | `toolcalls.py & 5-arm benchmark` |
| `hack/ci.sh · acceptance/` | Single local commit gate | `brand, vet, 3-OS, -race, M0–M2.12` |

<sub>TABLE 3 — CLEAN-ROOM REPOSITORY STRUCTURE · 25 GO PACKAGES + PORTABLE SKILLS & GATES</sub>

</details>
<!-- markframe:block:layout-table:end -->

<!-- markframe:block:sec-contributing:start -->
<a id="contributing"></a>
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="./brand/readme/section-sec-contributing.svg"/><source media="(prefers-color-scheme: light)" srcset="./brand/readme/section-sec-contributing-light.svg"/><img src="./brand/readme/section-sec-contributing.svg" width="100%" alt="07 -- Contributing &amp; License"/></picture>
</p>
<!-- markframe:block:sec-contributing:end -->

Changes come in as pull requests. `sh hack/ci.sh` is the one gate and it runs on your machine: there
is no hosted workflow to wait for. Every commit is signed off under the [DCO](DCO), and a subsystem
gets a specification under `docs/design/` before its code merges. [CONTRIBUTING.md](CONTRIBUTING.md)
has the steps, [GOVERNANCE.md](GOVERNANCE.md) says how decisions are made, and
[SECURITY.md](SECURITY.md) says how to report a vulnerability in private.

Licensed under [Apache-2.0](LICENSE) · Maintainer: `veronaimars` · Home: <https://tided.io>.

[Discovery Spec](docs/design/discovery.md) · [Design](docs/DESIGN.md) · [Requirements](docs/REQUIREMENTS.md) · [Phases](docs/PHASES.md) · [Decisions](docs/decisions/README.md) · [Contributing](CONTRIBUTING.md) · [Governance](GOVERNANCE.md) · [Security](SECURITY.md) · [DCO](DCO)

> The mascot is a hammerhead. It sees from every side, reports what it saw, and does not tell you what it means.

<!-- markframe:footer:start -->
---

<div align="center">

<sub>Built with [markframe](https://github.com/grassclaw/markframe)</sub>

</div>
<!-- markframe:footer:end -->
