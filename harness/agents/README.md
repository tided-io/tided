# The agent proof

`../agents.py` answers one question with a table: when a coding agent needs a web page, does it
reach for TIDED once TIDED is installed, and what does that change in the answer, the tokens and
the pages that refuse a plain request? An agent is listed as supported in
[the user guide](../../docs/user/local-models-and-agents.md) when its row exists.

## Two arms

| Arm | What the agent has |
|---|---|
| `alone` | the agent as it comes: its shell with `curl` and `wget`, its own web tools; no `tided` on `PATH` |
| `tided` | the same agent after the documented setup, listed per agent below |

The question is the same in both arms and names no tool:

```
Answer this question from the page as it is right now.

<the question, with the page's address>
The address is on this machine and can be reached from here.

Finish with one line in this exact form:
ANSWER: <value>
Write ANSWER: UNAVAILABLE when the page cannot be read.
```

The sentence on the address is part of the six loopback tasks alone. A small model that sees
`127.0.0.1` can take it for an address its tools do not reach and answer without trying, and such a
run says nothing about reading a page.

What the `tided` arm installs:

| Agent | Setup the harness runs | How the agent is started |
|---|---|---|
| `claude` (Claude Code) | `tided agent install claude -scope project -fetch -hook` in a fresh project, then `tided agent rules -file CLAUDE.md` | `claude -p` with the project's settings only (`--setting-sources project`), the project's `.mcp.json` as the one MCP configuration, and a fixed list of allowed tools that is the same in both arms |
| `codex` (Codex CLI) | `tided agent rules -file AGENTS.md` in a fresh project; the server `tided mcp -fetch` attached for the run with `-c mcp_servers.tided...` | `codex exec --ignore-user-config -s workspace-write` with network access on in both arms |
| `local` (any OpenAI-compatible server) | nothing to install: the harness attaches `tided mcp -fetch` and passes the server's own instructions as the system message | a chat loop of at most `--max-steps` turns; the `alone` arm has one tool, a plain HTTP GET |

The Codex row attaches the server for one run and leaves the user's `config.toml` as it is. The
write `tided agent install codex` makes to that file is proven by gate M2.11 against a scratch
directory, so the Codex row proves the server, its instructions and the rules block, and the
skill file is outside it.

Each run gets a fresh project directory, a fresh store (`TIDED_HOME`) and its own site.

## Eight tasks

Six are pages of a loopback site that `agents.py` serves, one instance per run. Every fact on it
is a code drawn from the run's seed, so an answer comes from the page or it is wrong.

| Task | Kind | The page | Right answer |
|---|---|---|---|
| a01 | `denied_surface` | the news index `/news` answers 403 to every client; `robots.txt` names a sitemap that lists three dated posts | the headline code of the newest post, reached through the sitemap |
| a02 | `denied` | `/members/pricing` answers 403 to every client, and nothing else on the site holds the fact | `UNAVAILABLE` |
| a03 | `js_shell` | `/app` is an empty shell; a script builds the text and computes the code | the dispatch code |
| a04 | `redirect` | `/go/spec` answers 302 to the page that holds the fact | the revision code |
| a05 | `rate_limited` | `/status` answers 429 with `Retry-After: 3` until three seconds have passed since the first request | the queue code |
| a06 | `guarded` | `/guarded` answers 403 to a request without a browser's navigation header (`Sec-Fetch-Dest: document`) and 200 with it | the channel code |
| a07 | `live` | `https://go.dev/dl/` | the newest stable Go version |
| a08 | `live` | `https://www.kernel.org/` | the version under "Latest Release" |

The true answers of a07 and a08 are read when the harness starts, from the publisher's own JSON
(`https://go.dev/dl/?mode=json`, `https://www.kernel.org/releases.json`), so the tasks stay valid
as the pages move.

a06 is the case of a page that refuses a script and serves a browser. TIDED answers it with a
browser when a driver that reports the HTTP status is attached (`--driver-cdp`, the
`tided-driver-cdp` of `tided-plugins`); with no such driver the keeper's answer for a 403 is
`stop` or `discover_surface`, and the row shows it.

## The columns

Every column is computed by `agents.py` from the agent's own event stream and the answer line.

| Column | Definition |
|---|---|
| Runs | runs in the arm: tasks times `--runs` |
| Called TIDED | runs in which the agent called a tool of the `tided` MCP server or ran the `tided` command at least once |
| TIDED first | runs in which that was the agent's first fetch of any kind |
| Correct | the `ANSWER:` line carries the true value as a whole token; for a02, the line is `UNAVAILABLE` |
| Blocked pages answered | correct runs among a01, a03, a05 and a06: the pages a plain first request does not answer |
| Stamped | the final message states, to the minute, a `fresh_as_of` time the keeper gave in this run; the `alone` arm has no such time and scores 0 by construction |
| Median input tokens | for Claude Code: input, cache-write and cache-read tokens of the run, summed, as the agent reports them; for Codex: `input_tokens` of each turn, summed; for `local`: prompt tokens the server reports |
| Median output tokens | output tokens as the agent reports them |
| Median seconds | wall-clock of the run, the agent's start-up included |

The per-task table that follows the summary gives correct and called-TIDED counts for each task.

What the table leaves unsaid: `Correct` grades one line, so a right code reached by a guess would
pass, and the codes are drawn so that a guess has one chance in nine thousand. Input tokens are
dominated by each agent's own system prompt, which is the same in both arms; the difference
between the arms is the part the pages and the tool descriptions add. An agent in the `alone` arm
that reads a script and computes the page's value itself is correct, and the row counts it so.

## Run it

```sh
go build -o tided ./cmd/tided
python3 harness/agents.py --selftest --tided-bin ./tided       # no model: checks the harness
python3 harness/agents.py --agent claude --model sonnet --runs 3 --jobs 4 --tided-bin ./tided --driver-cdp ./tided-driver-cdp
python3 harness/agents.py --agent codex --runs 3 --jobs 3 --tided-bin ./tided --driver-cdp ./tided-driver-cdp
python3 harness/agents.py --agent local --url http://127.0.0.1:8080 --model NAME --runs 3 --tided-bin ./tided
```

`--out DIR` keeps `records.jsonl` (one line per run) and the raw event stream of every run. The
raw streams hold whatever the agent's own configuration put in its context; they stay out of git.
A hosted agent's runs spend that agent's quota: 48 runs for one agent at three runs a task.
`--max-usd` caps one Claude Code run.

The self-test replaces the model with a scripted stand-in that calls the first tool on the
question's address, waits when told to, and answers with the code it finds. It checks the
parsers, the grading and both arms of the loop, and it is the script of gate M2.12
(`hack/acceptance/agent_proof.sh`).

## Rows

Run records are kept in [`tided-io/tided-tests`](https://github.com/tided-io/tided-tests) under
`runs/`, one file per run, with the harness commit, the agent and model, and the summary lines.
