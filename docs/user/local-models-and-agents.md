# Using TIDED Across Claude Code, Codex, Antigravity, and Local Hugging Face Models

TIDED is built around one static `CGO_ENABLED=0` binary, one checked-in manifest (`tided.toml`),
two portable Agent Skills (`skills/tided-fetch/SKILL.md` and `skills/tided-discover/SKILL.md`), and
one stdio MCP server (`tided mcp`), read-only unless you start it with `-fetch`. Every agent on your machine shares the same local keeper daemon (`R-05`) and reads
the exact same fresh, provenance-stamped snapshots (`fresh_as_of`, `changed_since`, `sha256`).

## 1. Build Once

```sh
CGO_ENABLED=0 go build -o ./tided ./cmd/tided
# Optionally place `tided` on your PATH (for example /usr/local/bin/tided)
```

## 2. Connect Your Agent

One command registers the MCP server and the two skills with each harness:

```sh
tided agent install all -dry-run     # print every diff and command; change nothing
tided agent install all              # Claude Code, Codex and Antigravity, for this user
tided agent status                   # what is registered where
tided agent uninstall all            # take TIDED's entries out again
```

| Harness | MCP registration | Skills |
|---|---|---|
| **Claude Code** | `claude mcp add --scope user tided -- <tided> mcp` (run for you) | `~/.claude/skills/` |
| **Codex** | `[mcp_servers.tided]` in `~/.codex/config.toml`, between `# tided:begin` and `# tided:end` | `~/.codex/skills/` |
| **Antigravity** | `mcpServers.tided` in `~/.gemini/config/mcp_config.json` | `~/.gemini/config/skills/` |

`-scope project -dir .` writes files to check in beside the code instead: `.mcp.json` and
`.claude/skills/` for Claude Code, `.agents/mcp_config.json` and `.agents/skills/` for Antigravity.
Codex reads one user-level file.

These files belong to other programs, so the installer holds itself to a few rules. It prints the
diff before it writes. It changes TIDED's own entry and no other byte. It keeps the file as it was
beside it as `<file>.tided-bak-<time>`. A file it does not fully understand (a comment in JSON, a
`[mcp_servers.tided]` table you wrote yourself) is left alone with a message, and the exit status is
then 1. A second run changes nothing.

**How the agent knows to use it.** Once registered, the server tells the agent in its MCP
`instructions` what the tools are for and what to do for a page that is not kept. The `tided-fetch`
skill covers one page: which call to make, what each `next` value means, and what to do after
`curl` or `wget` came back blocked. Three options add to that:

| Option | What it adds |
|---|---|
| `-fetch` | The `tided_fetch` tool, so the agent reads a page in one tool call. See the note below. |
| `-default-project notes` | The project to serve when the agent is opened outside a directory with a `tided.toml`. |
| `-hook` (Claude Code) | After a plain `curl` or `wget` GET fails or returns a `4xx`, a `5xx` or a script shell, one line of context names the TIDED call for the same URL. The hook makes no request and cannot block a command. |

`tided agent rules` prints a short block for `AGENTS.md`, `CLAUDE.md` or `GEMINI.md`, and
`tided agent rules -file AGENTS.md` writes it between `<!-- tided:begin -->` and
`<!-- tided:end -->`.

> **`-fetch` is an outbound channel.** The default server reads the local store and has no network
> path (`R-18`, `R-64`). With `-fetch` the agent gains a tool that requests URLs it chooses, and a
> model that has read untrusted text can put that text into a URL. The tool is bounded: one GET per
> call, `robots.txt` and pacing as for any fetch, no method, header or body argument, and
> `-fetch-per-day` fetches per harness per day (200 by default). Turn it on for an agent that
> already has a network tool, or hold it to hosts you name:
> `tided agent install claude -fetch -fetch-allow 'docs.example.org,*.example.net'`.

By hand, the same registration is `claude mcp add tided -- /path/to/tided mcp`, or the stdio
command `/path/to/tided mcp` in the harness's MCP config, with `skills/tided-fetch` and
`skills/tided-discover` copied into its skills directory.

> **Read vs. crawl separation (`R-18`):** `tided mcp` without `-fetch` is read-only (`tided_list`,
> `tided_read`, `tided_grep`, `tided_versions`, `tided_diff`, `tided_removals`). Agents run
> `tided discover`, `tided gate`, and `tided sync` through their shell tool so read endpoints never
> gain crawl or file-write privileges.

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

`-auto` makes the HTTP fetch and, when the page is a script shell or empty, one fetch with an
installed browser driver. Each step it took is listed in `hops`. It stops on a `404`, a rate limit
and a `robots.txt` refusal, and says so. The page content is in `files[0].content` (base64);
without `-json` the text goes to stdout and the hops to stderr.

A `403` is the site's answer. `-auto` tries a browser for it only with an external driver that
reports the HTTP status of the page it loaded (`cdp`, `playwright`), because the built-in browser
reads the rendered page alone and would hand back the text of a refusal page. With the built-in
browser only, the answer to a `403` is `next = stop`, or `discover_surface` when the site has a
feed or a sitemap that serves the content.

With the MCP tool turned on (`tided mcp -fetch`, §2) the same flow is one tool call,
`tided_fetch` with a `url`, and the answer carries the same `outcome`, `reason` and `next`.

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
