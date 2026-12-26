# Using TIDED Across Claude Code, Codex, Antigravity, and Local Hugging Face Models

TIDED is built around one static `CGO_ENABLED=0` binary, one checked-in manifest (`tided.toml`),
one portable Agent Skill (`skills/tided-discover/SKILL.md`), and one read-only stdio MCP server
(`tided mcp`). Every agent on your machine shares the same local keeper daemon (`R-05`) and reads
the exact same fresh, provenance-stamped snapshots (`fresh_as_of`, `changed_since`, `sha256`).

## 1. Build Once

```sh
CGO_ENABLED=0 go build -o ./tided ./cmd/tided
# Optionally place `tided` on your PATH (for example /usr/local/bin/tided)
```

## 2. Install the Portable Discovery & Self-Heal Skill

The same open-standard skill file at [skills/tided-discover/SKILL.md](../../skills/tided-discover/SKILL.md)
works verbatim across Claude Code, Codex, and Antigravity:

| Agent | Skill directory | MCP attachment |
|---|---|---|
| **Claude Code** | Symlink or copy `skills/tided-discover` into `~/.claude/skills/tided-discover` | `claude mcp add tided -- /path/to/tided mcp` (run inside project dir with `tided.toml`) |
| **Codex** | Symlink or copy `skills/tided-discover` into `~/.codex/skills/tided-discover` | Register stdio MCP server command `/path/to/tided mcp` in Codex MCP config |
| **Antigravity** | Symlink or copy `skills/tided-discover` into `~/.agents/skills/tided-discover` | Register stdio MCP server command `/path/to/tided mcp` in MCP config |

> **Read vs. crawl separation (`R-18`):** `tided mcp` is intentionally read-only (`tided_list`,
> `tided_read`, `tided_grep`). Agents run `tided discover`, `tided gate`, and `tided sync` through
> their shell tool so read endpoints never gain crawl or file-write privileges.

## 3. Local Hugging Face / Qwen / Gemma Models (Zero Cloud Dependency)

Any local model served behind an OpenAI-compatible HTTP endpoint — **Ollama**, **llama.cpp
`llama-server`**, **vLLM**, or a local Hugging Face `transformers` server — connects directly to
TIDED's bounded MCP reads with zero vendor SDK:

```sh
# 1. Discover and sync sources once
tided discover -mode surface -emit-toml https://www.govinfo.gov/app/collection/USCODE > tided.toml
tided sync -once

# 2. Point the zero-dependency reference harness at your local OpenAI-compatible server
#    (llama-server, Ollama http://127.0.0.1:11434, or vLLM http://127.0.0.1:8000)
python3 harness/toolcalls.py \
  --url http://127.0.0.1:8080 \
  --model qwen3 \
  --mcp
```

See [docs/user/grounded-small-models.md](grounded-small-models.md) for the measured 5-arm proof
showing how TIDED's bounded envelopes lift a local CPU model from stale memory bluffing (`21/24`
stale) to grounded, stamp-cited answers (`21/24` correct at `1,932` average tokens).

## 4. Reading One Page, With the Next Step Named

To read a web page, an agent runs:

```sh
tided fetch https://example.org/some/page -auto -json
```

The answer is one JSON object. `outcome` says what happened (`fetched`, `unchanged`, `incomplete`,
`failed_retryable`, `failed_permanent`, `failed_config`), `reason` and `status` say why, and `next`
names the one step to take: `done`, `wait` (with `retry_after_s`), `retry`, `relocate`,
`discover_surface`, `reader:pdf`, `reshape:raw`, `fix_config` or `stop`. `next_command` spells the
step as a `tided` command when there is one. A failed fetch prints the same object and exits
non-zero, so the agent reads the reason in place of guessing from an error line.

`-auto` makes the HTTP fetch and, when the page is a script shell, empty or refused with a `403`,
one fetch with an installed browser driver. Each step it took is listed in `hops`. It stops on a
`404`, a rate limit, a `robots.txt` refusal and a second refusal, and says so. The page content is
in `files[0].content` (base64); without `-json` the text goes to stdout and the hops to stderr.

A plain `tided fetch <url> -json` makes the single fetch and reports `next` without taking it.

## 5. Composable Escalation: Agent-Driven vs. Graphula Formulaic

Your agent does not have to rely on TIDED's built-in maneuvers (`surface`, `relocate`, `dig`):

```sh
# Atomic single-URL observation (1 /robots.txt + 1 target GET, zero recursive crawling)
tided discover -mode probe -features https://www.govinfo.gov/app/collection/USCODE \
  | tided gate -input - -graph examples/policy-gate/discovery-escalation.graphula.json -output action
```

- **With an operator-installed `graphula` binary:** deterministic 3-valued formula math decides
  `stop_robots_disallow`, `inspect_robots_block`, `run_relocate`, `adopt_feed`, `run_surface`,
  `escalate_xhr_driver`, `escalate_browser_driver`, `inspect_frames`, `adopt_links_or_dig`, or
  `adopt_page` — preserving honest JSON `null` boundaries outside model weights.
- **Without `graphula`:** any agent reads `tided discover -mode probe <url>` JSON directly and
  chooses its own escalation path (including plugging in a custom `-driver <slug>` such as
  Playwright or a lightweight Rust/Zig CDP browser, or a custom `-search <slug>` adapter).
