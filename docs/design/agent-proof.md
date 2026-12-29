# The agent proof: two arms, one task set, a row per agent

> Status: design for M2.12 (R-68). Builds on [agent-attach.md](agent-attach.md) (M2.11) and
> [typed-fetch-results.md](typed-fetch-results.md) (M2.10). The harness and its columns are
> described for a reader in [`harness/agents/README.md`](../../harness/agents/README.md).

## 1. Problem

M2.11 gives an agent three ways to learn that TIDED reads web pages: the MCP server's
instructions and tool descriptions, a skill, and a rules block, with a hook for Claude Code. Its
gate proves the files are written correctly. It does not show that an agent, given a question
about a page, then calls TIDED, or that the answer is better when it does. A claim that an agent
is supported needs that shown, per agent, with numbers a reader can reproduce.

## 2. Goals and non-goals

Goals:

- One harness that drives each agent headless over one task set in two arms: the agent as it
  comes, and the same agent after the documented setup.
- Columns a user reads: did it ask for the page, did the tools deliver it, was the answer right, did
  it call TIDED unprompted, does the answer carry the keeper's read time, what did it cost.
- Tasks whose answer comes from the page or is wrong: every fact on the harness's own site is
  drawn per run, and the live tasks read their truth from the publisher when the run starts.
- A check of the harness itself that needs no model, so the gate runs anywhere.

Non-goals:

- A model leaderboard. The row describes an agent with TIDED against the same agent without it.
- A measure of bot checks on the open web. The site models four ways a page fails a plain
  request (403 for everyone, a script shell, a pause, a browser-only page); it claims nothing
  about any real site's defences.
- Tuning the routing text to the task set. A change to the instructions, the skill or the rules
  block is made for a reason that holds outside the harness, and the rows are run again.

## 3. Design

### 3.1 Arms and isolation

`alone` and `tided` differ in what `tided agent install` and `tided agent rules` write, and in
whether `tided` is on `PATH`. Everything else is held equal: the question text, the allowed tools,
the model. Each run has a fresh project directory, a fresh `TIDED_HOME`, and its own instance of
the site on its own port, so no file, stored page or rate-limit clock crosses runs. The harness
writes nothing to the user's own agent configuration: Claude Code runs with the project's settings
only and the project's `.mcp.json`; Codex runs with `--ignore-user-config` and the server attached
by a command-line override.

### 3.2 Tasks

Six loopback tasks, one per way a page meets a request: a 403 with the content reachable through
the site's sitemap, a 403 with nothing to reach (the right answer is `UNAVAILABLE`), a script
shell, a redirect, a 429 with `Retry-After`, and a page that answers a browser and refuses a
script. Two live tasks on public pages with a machine-readable truth. The question names the page
and no tool, and asks for one `ANSWER:` line, so grading is a comparison of one value. For the
loopback pages it adds that the address can be reached from here: a small model otherwise answers
that a local address is out of its reach, without a call.

### 3.3 What is read from the agent

The harness reads each agent's own event stream (`claude -p --output-format stream-json`,
`codex exec --json`, or its own chat loop for a local model): every tool call, the tool results,
the final message and the token counts. A call counts as TIDED when it is a tool of the `tided`
MCP server or a shell line whose program is `tided`. A fetch counts as direct when the program is
`curl` or `wget`, or the tool is the agent's own web fetch.

A run is scored by where it ended: right, delivered and answered wrong, asked and not delivered, or
never asked. One count of right answers hid which of the three went wrong, and gave a model that
called nothing the point for the page nobody can read. A run that breaks off is scored by what it
did until then and counted in a column of its own. The definitions are in
[`harness/agents/README.md`](../../harness/agents/README.md#where-a-run-ends).

### 3.4 The self-test

`agents.py --selftest` replaces the model with a scripted stand-in behind the same
chat-completions interface. It runs the six loopback tasks in both arms through the real site,
the real `tided mcp -fetch` server and the real grading, and asserts what must hold with no model
in the loop: a plain GET follows the redirect and waits out the pause, cannot read the script
shell or the browser-only page, and the keeper reads the script shell with a browser when one is
installed. A stand-in that calls nothing, one whose server breaks off, and a program in the place of
the two hosted agents that fails or has to be stopped check the other ways a run can end, and the
kept runs are scored again from their streams. It also feeds the two stream parsers a sample of each
agent's events.

## 4. Requirement

R-68: an agent is named as supported in the user guide when a run record of `harness/agents.py`
exists for it; the harness is checked with no model by `agents.py --selftest` (gate M2.12).

## 5. Test plan

- Gate M2.12, `hack/acceptance/agent_proof.sh`: builds the binary and runs the self-test.
- Rows: `agents.py --agent claude` and `--agent codex`, three runs a task, listed in
  [the user guide](../user/local-models-and-agents.md#which-agents-have-a-row) with the harness
  commit, the agent version and the model.
- A local-model row is run on a machine the owner names for it, with `--agent local`.
