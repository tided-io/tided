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
| **Codex** | the table `[mcp_servers.tided]` in `~/.codex/config.toml` | `~/.codex/skills/` |
| **Antigravity** | `mcpServers.tided` in `~/.gemini/config/mcp_config.json` | `~/.gemini/config/skills/` |

`-scope project -dir .` writes files to check in beside the code instead: `.mcp.json` and
`.claude/skills/` for Claude Code, `.agents/mcp_config.json` and `.agents/skills/` for Antigravity.
Codex reads one user-level file.

Codex may ask you before it runs a TIDED tool. A scripted `codex exec` cannot ask and cancels the
call. Codex's own settings decide it: `default_tools_approval_mode` in the table
`[mcp_servers.tided]`, for one. Another `tided agent install codex` keeps what you set there:
`enabled`, `enabled_tools`, `disabled_tools`, `default_tools_approval_mode` and `tools`.

These files belong to other programs, so the installer holds itself to a few rules. It prints the
diff before it writes. It changes TIDED's own entry and no other byte. It keeps the file as it was
beside it as `<file>.tided-bak-<time>`. A file it does not fully understand (a comment in JSON, a
Codex `mcp_servers` written as an inline table) is left alone with a message, and the exit status is
then 1. A second run changes nothing. The entry named `tided` is the installer's: one you wrote
under that name is replaced, with the diff shown first. Servers you add later with
`codex mcp add` or by hand stay as they are, wherever that program puts them.

**How the agent knows to use it.** Once registered, the server tells the agent in its MCP
`instructions` what the tools are for and what to do for a page that is not kept. The `tided-fetch`
skill covers one page: which call to make, what each `next` value means, and what to do after
`curl` or `wget` came back blocked. Three options add to that:

| Option | What it adds |
|---|---|
| `-fetch` | The `tided_fetch` tool, so the agent reads a page in one tool call. See the note below. |
| `-fetch -fetch-driver playwright` | The same tool, and every page is read with this browser: `chrome` (built in), `browser`, `cdp`, `playwright` or another installed driver. Slower than the default, which tries a plain fetch first and opens a browser when the page needs one. `chrome` reports no HTTP status, so a page that refuses the reader comes back as the page; the other three report it as a refusal. |
| `-default-project notes` | The project to serve when the agent is opened outside a directory with a `tided.toml`. |
| `-hook` (Claude Code) | After a plain `curl` or `wget` GET fails or returns a `4xx`, a `5xx` or a script shell, one line of context names the TIDED call for the same URL. The hook makes no request and cannot block a command. |

`tided agent rules` prints a short block for `AGENTS.md`, `CLAUDE.md` or `GEMINI.md`, and
`tided agent rules -file AGENTS.md` writes it between `<!-- tided:begin -->` and
`<!-- tided:end -->`.

> **`-fetch` is an outbound channel.** The default server reads the local store and has no network
> path (`R-18`, `R-64`). With `-fetch` the agent gains a tool that requests URLs it chooses, and a
> model that has read untrusted text can put that text into a URL. The tool is bounded: one URL per
> call, asked for with `GET`, `robots.txt` and pacing as for any fetch, no method, header or body
> argument, and `-fetch-per-day` fetches per harness per day (200 by default). A page that needs a
> browser is opened in one, and the page's own scripts can then send requests of any kind, as they do
> for every visitor. With a list of hosts no browser is started. Turn the tool on for an agent that
> already has a network tool, or hold it to hosts you name:
> `tided agent install claude -fetch -fetch-allow 'docs.example.org,*.example.net'`.

By hand, the same registration is `claude mcp add tided -- /path/to/tided mcp`, or the stdio
command `/path/to/tided mcp` in the harness's MCP config, with `skills/tided-fetch` and
`skills/tided-discover` copied into its skills directory.

> **Read vs. crawl separation (`R-18`):** `tided mcp` without `-fetch` is read-only (`tided_list`,
> `tided_read`, `tided_grep`, `tided_versions`, `tided_diff`, `tided_removals`). Agents run
> `tided discover`, `tided gate`, and `tided sync` through their shell tool so read endpoints never
> gain crawl or file-write privileges.

### Which agents have a row

An agent is listed here when `harness/agents.py` has run it: eight tasks in two arms, the agent as
it comes (`alone`) and the agent after the setup above (`tided`), three runs a task. The question
names the page and no tool. Method and column definitions are in
[`harness/agents/README.md`](../../harness/agents/README.md).

Run on 2026-12-26 at commit `018c9a4` with `python3 harness/agents.py --agent claude --model
sonnet --runs 3` and `--agent codex --model gpt-6.3-astra --runs 3`, each with
`--driver-cdp` naming `tided-driver-cdp`; scored again on 2026-12-29 with `--rescore`.

| Agent | Model | Arm | Runs | Right | Asked, not delivered | Blocked pages right | Called TIDED | TIDED first | Stamped | Median input tokens | Median seconds |
|---|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| Claude Code 2.1.358 | `claude-sonnet-5-6` | `alone` | 24 | 18 | 6 | 6 of 12 | 0 | 0 | 0 | 44 131 | 6.7 |
| Claude Code 2.1.358 | `claude-sonnet-5-6` | `tided` | 24 | 24 | 0 | 12 of 12 | 23 | 17 | 7 | 72 384 | 7.4 |
| Codex CLI 0.180.0-alpha.5.1 | `gpt-6.3-astra` | `alone` | 24 | 21 | 3 | 9 of 12 | 0 | 0 | 0 | 44 436 | 12.3 |
| Codex CLI 0.180.0-alpha.5.1 | `gpt-6.3-astra` | `tided` | 24 | 24 | 0 | 12 of 12 | 24 | 24 | 0 | 55 759 | 15.1 |

What the rows say, and what they leave open:

- Both agents asked for the page in every run, and no run stated a wrong value. What went wrong
  alone was the delivery: neither got the page that answers a browser and refuses a script, three
  runs of three, and Claude Code also stopped at a `403` whose content the site's sitemap leads to.
- With TIDED installed both agents called it without being told to and answered every task.
- The `tided` arm costs more input tokens and about a second or three more per task. For Claude
  Code the difference is one more turn, the step that loads a deferred MCP tool. The keeper also
  makes more requests to a site than one `curl` does: `robots.txt` before each fetch, and for a
  refused page a probe and one browser attempt.
- An answer that states the keeper's read time is rare when the question does not ask for one:
  7 of 24 for Claude Code, 0 of 24 for Codex.
- The browser-only page is answered through `tided-driver-cdp`, the driver that reports the HTTP
  status. With no such driver attached the keeper answers a `403` with `stop` or
  `discover_surface` and starts no browser.
- The Codex row attaches the server for the run and writes the rules block; the skill file is
  outside it. Antigravity has no headless command on the machine that ran this, so it has no row:
  `tided agent install antigravity` writes its files, and gate M2.11 proves the write. A local
  model is run with `--agent local` on a machine chosen for it.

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
installed browser driver. A site that answers "come back in a few seconds" (a `429` or a `503` with
a `Retry-After` of at most 10 seconds) is asked once more after that time. `-auto` stops on a `404`,
on any other `429` or `5xx` and on a `robots.txt` refusal, and says so. Each step it took is listed
in `hops`. The page content is in `files[0].content` (base64); without `-json` the text goes to
stdout and the hops to stderr. The tool `tided_fetch` works the same way.

The browser fetch goes to TIDED's own driver (`browser`, from `tided-browser`) when it is installed,
then to the built-in browser, `cdp` or `playwright`.

A short page with scripts whose words change at every load, such as one that prints the time, comes
back as `incomplete` with its text.

A `403` is the site's answer. `-auto` tries a browser for it only with an external driver that
reports the HTTP status of the page it loaded (`cdp`, `playwright`, `browser`), because the built-in browser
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
