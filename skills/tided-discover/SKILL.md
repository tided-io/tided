---
name: tided-discover
description: Discover authoritative living web sources from topics or domains, self-heal broken/404 sources, compose custom escalation paths (atomic probe + Graphula formula gate or custom drivers), and serve bounded fresh context over MCP across Claude Code, Codex, Antigravity, and local Hugging Face models.
---

# TIDED Discovery, Self-Healing & Composable Escalation Skill

Use this portable skill with **Claude Code**, **Codex**, **Antigravity**, or any shell-capable local agent to turn vague topics or broken URLs into clean, polite, continuously fresh `tided.toml` sources without scraping nav-bar noise or hallucinating stale model memory.

## Core Methodology (Surface-Down, Null-Honest)

1. **Prefer machine-readable heartbeats over HTML scrapes:** crack thin JS portals down to verified RSS/Atom/JSON/sitemap/download surfaces that support `ETag`/`Last-Modified` (`304 Not Modified`) before escalating to a headless browser.
2. **Never confuse missing data with zero:** `tided discover -features` exports JSON `null` for unobserved dimensions and separates `robots_outcome` (`explicit_allow`, `explicit_disallow`, `absent`, `html_non_robots`, `http_error`, `network_error`) so you never mistake a WAF challenge on `/robots.txt` for an explicit `Disallow:`.
3. **Never silently mutate config:** `tided discover` is strictly read-only. Review proposed `tided.toml` blocks or relocation candidates before writing `tided.toml` and running `tided sync -once`.
4. **Keep read authority separate from crawl authority:** `tided mcp` is strictly read-only (`tided_list`, `tided_read`, `tided_grep`). Run `tided discover` and `tided sync` via CLI.

## Choose Your Escalation Track

### Track A — Composable Atomic Primitives (Agent-Driven or Formulaic via Graphula)

Use this track when your agent wants full control over each escalation hop, or wants deterministic 3-valued formula decisions outside LLM weights:

```sh
# 1. Optional topic -> seed URLs (0 target fetches; 0 third-party snippets retained)
tided discover -query "<topic>" -search brave -search-only

# 2. Atomic single-URL observation (1 /robots.txt + 1 target GET; zero recursive fetches)
tided discover -mode probe <url>
tided discover -mode probe -features <url>

# 3. Optional formulaic decision via external Graphula binary (0 LLM guesswork)
tided discover -mode probe -features <url> \
  | tided gate -input - -graph examples/policy-gate/discovery-escalation.graphula.json -output action
```

Route each Graphula `action` (or inspect `tided.discovery/v1` directly to pick your own path):

| Decision / Signal | Next Step |
|---|---|
| `stop_robots_disallow` | Stop politely and respect the site's explicit `robots.txt` `Disallow:` |
| `inspect_robots_block` | `/robots.txt` returned a WAF HTML challenge or HTTP error — look for an official API/RSS feed or operator-approved driver |
| `run_relocate` | Run `tided discover -mode relocate <url>` (or `-project P -module M -mode relocate`) |
| `adopt_feed` | Emit `tided.toml` with `shape = "feed"` — skip browsers |
| `run_surface` | Run `tided discover -mode surface -emit-toml <url>` to expand seed-matching sitemaps and verify conventional feeds |
| `escalate_xhr_driver` / `escalate_browser_driver` | Escalate to `-driver chrome` or an operator-installed external driver (`-driver <slug>`, e.g., Playwright or a lightweight Rust/Zig CDP browser) |
| `adopt_links_or_dig` | Adopt `shape = "links"`, or run `tided discover -mode dig -max-depth 2 -max-pages 6 <url>` to catalog deeper pages/PDFs/ZIPs |

### Track B — Built-In TIDED Maneuvers (Fast One-Shot)

```sh
# Start from a topic (BYOK brave, google, searxng, or custom tided-search-<slug>)
TIDED_SEARCH_BRAVE_API_KEY=... tided discover -query "<topic>" -search brave -emit-toml

# Surface discovery on a known portal or thin SPA
tided discover -mode surface -emit-toml <url>

# Recover a moved / 404 source without mutating disk
tided discover -mode relocate <broken-url>

# Bounded multi-hop dig into tables, pagination, PDFs/ZIPs
tided discover -mode dig -max-depth 2 -max-pages 6 -match "<regex>" -artifact-ext .pdf,.zip <url>

# One-shot isolated fetch, JS render timer, or PNG snapshot (no tided.toml required)
tided fetch <url> -driver chrome -render-wait 2s -screenshot-out shot.png
TIDED_DRIVER_CDP=./tided-driver-cdp tided fetch <url> -driver cdp -render-wait 2500ms -wait-selector "main" -full-page -screenshot-out full.png
```

## Standard Playbooks

### 1. Self-Heal Broken or Stale Sources
1. Run `tided status -json` and identify modules with `stale: true`, HTTP `404`/`410`, or link-count collapse.
2. For each broken module, run `tided discover -project <P> -module <M> -mode relocate`.
3. Verify `relocation_candidates[0]` (`status: 200`, `match_signals`, `evidence_sha256`, expected origin).
4. Update `source = "..."` in `tided.toml` (or open a reviewable diff/PR), then run `tided sync -once` and confirm `stale: false`.

### 2. Expand Coverage for a New Topic (e.g., Macro/ETF Catalysts, Advisories, Filings)
1. Break the topic into 4–8 concrete primary-source angles (official agency calendars, statutory/regulatory RSS, filings/releases, index notices).
2. Run `-query "<angle>" -search <provider> -search-only` (or `-emit-toml`) for each angle.
3. Probe or gate ambiguous URLs (`-mode probe -features` → Graphula gate or agent review), dropping SEO blogs, paywalls, and unrecoverable shells.
4. Merge vetted `[[module]]` entries into `tided.toml` with appropriate `schedule` (`15m`–`24h`), run `tided sync -once`, start `tided daemon`, and serve every connected agent via `tided mcp`.
