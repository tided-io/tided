# The reference harness (open starter)

TIDED keeps an agent's grounding current and bounded (`docs/DESIGN.md`). This directory provides a
minimal open starter loop showing how any coding agent or local model connects to `tided mcp`,
verifies bounded-read cost vs. raw live fetching, and attaches custom skills, external
`fetch-worker` drivers, and `graphula/v1` policy gates (`docs/user/extending.md`). It has zero
dependencies beyond Python 3 and an OpenAI-compatible chat server.

## Scope

This starter loop demonstrates bounded tool calls and source-grounded reads against `tided mcp` for
a small local model. The keeper daemon maintains sources and serves exact, bounded reads; external
agent orchestrators, multi-agent desk loops, and domain skill packs live outside this repository
and attach over TIDED's open wire contracts ([DR-003](../docs/decisions/DR-003-open-source-scope-and-contracts.md),
[DR-006](../docs/decisions/DR-006-structural-capture-and-policy-export.md)).

## Starter scripts and the use-case test

`toolcalls.py` tests bounded read mechanics against a source tree. `usecases/` tests what TIDED
exists for: an agent that needs an external fact, current as of now, at bounded token cost, with
the truth read from the live source at run time. Its method and columns are in
[usecases/README.md](usecases/README.md).

| File | Form | Tools | Proves |
|---|---|---|---|
| `toolcalls.py` | read-only questions over one source tree or `tided mcp` | `list_dir`, `read_file`, `grep` (or `tided_list`, `tided_read`, `tided_grep`) | bounded tool-call reliability and solved rate with `fresh_as_of` attached |
| `usecases.py` | live external fact comparison (`alone`, `fetch`, `tided`, `memory`, `memfetch`) | raw `fetch_url` vs. TIDED MCP tools | bounded token cost vs. unbounded raw fetch spread (R-35, R-36) |
| `changed.py` | change-detection truth verifier | snapshot hash vs. live refetch | whether declared sources changed since the previous snapshot |
| `agents.py` | hosted and local agents on one task set (`alone`, `tided`) | the agent's own tools vs. the agent after `tided agent install` | whether an agent calls TIDED unprompted and what that changes; method in [agents/README.md](agents/README.md) (R-68) |

Every tool result is cut to 60 000 characters before entering model context; malformed tool calls
return an error string and are counted, never retried silently.

## What a row measures

A row is the harness's own `SUMMARY` line. Every column comes from code in `toolcalls.py`, not from a
judgement, and the definitions are these:

| Column | Definition |
|---|---|
| Tool calls | structured tool calls the model emitted, over every task and run, plus any tool call it wrote as prose instead of a structured call (counted as a call and as malformed) |
| Well-formed | calls whose arguments parsed as JSON, named one of the offered tools, carried every required argument with the declared type and nothing extra. A malformed call gets an error string back as its result and is counted; it is never retried silently |
| Finished | the model ended the task with a plain answer and no tool call within `--max-steps` model turns (8), and that answer was not a tool call written as text. Not finished means it hit the step limit or never stopped calling tools |
| Solved | finished, and the answer contains one of the task's expected strings, case-insensitively. A substring check, nothing more |
| Steps per task | model turns per task, counting the final answer. 2.00 means one tool call then the answer every time |
| Seconds per task | wall-clock inside the server round trips for the task; tool execution on the operator side is not counted |

What "solved" does not say: it grades the presence of a fact, not the prose, not whether the answer
named its source, not whether the model read more than it needed. It can pass for the wrong reason
and fail a right answer phrased another way. Both have happened. In the Linux row, t09 asked how many
decision records the tree holds; the tree had four, the model said four, and the check passed
because the expected string "3" sits inside "DR-003" in the answer. The tree temporarily held
four draft records during that 2026-11-10 run and holds three open-source records (`DR-001`..`DR-003`)
today. t12 passes on any answer that commits to yes or no; its second
half, naming another root file, is not checked. The full answers and the trace of every call are in
`results/toolcalls.jsonl` after a run, and that file is what to read when a row looks too good.

The rule itself is not checked by the harness. It is a sentence in the system prompt; whether the
model obeyed it shows in the trace (did it read before it answered) and in the misses.

### The task set

`tasks/tree.json`: twelve single-fact questions about this repository's own documents, each with
the strings that count as solved. They are deliberately easy. The point is the discipline (read,
then answer), not the difficulty.

| Id | Question | Counts as solved |
|---|---|---|
| t01 | What value does current_phase have in docs/PHASES.md? | `M2` |
| t02 | What is the default value of tokens_per_day in the manifest example in docs/DESIGN.md? | `400000` or `400,000` or `400_000` or `400 000` |
| t03 | What is the file name of the unix socket the daemon listens on, according to docs/DESIGN.md? | `tided.sock` |
| t04 | What is the Go module path of the MCP SDK named in docs/DESIGN.md? | `modelcontextprotocol/go-sdk` |
| t05 | Which requirement id in docs/REQUIREMENTS.md says that no step of install or operation needs root? | `R-27` |
| t06 | What is the title of milestone M1 in docs/PHASES.md? | `manifest` |
| t07 | Which numbered section of docs/DESIGN.md is about launchd? | `5.6` |
| t08 | Which decision record in docs/decisions decides the open-source scope and contract boundary? | `DR-003` |
| t09 | How many decision records (files named DR-*) are in docs/decisions, and what are their ids? | `three` or `3` |
| t10 | What is the name of the script the README says to run before every commit? | `check.sh` |
| t11 | In the MCP envelope described in docs/DESIGN.md, which field carries the UTC time of the last successful fetch that produced the content? | `fresh_as_of` |
| t12 | Does the repository contain a file named LICENSE at its root? Answer yes or no and name one other root-level markdown file. | `yes` or `no` |

### What this is not

Not an industry benchmark. When a model is "tested" in public it usually means one of the published
sets with thousands of items and a leaderboard: for tool calling, BFCL (the Berkeley Function
Calling Leaderboard) and tau-bench; for coding agents, SWE-bench Verified and Terminal-Bench; for
knowledge and reasoning, MMLU-Pro and GPQA. Nothing here is comparable to any of those, and no row
here says how good the model is in general.

What a row does say is narrower and controlled: the same model, the same questions, the same
machine, with one thing changed in how the harness bounded and sourced the model's context. On the
Mac that one change moved the solved rate from 67% to 100%. That is a measurement of the harness,
not a rating of the model. The Linux row adds that the same loop does the same job on a CPU box.
The step that would turn "the rule helps" into a claim others can check is to run BFCL or tau-bench
against the same local server with the rule on and off; both take any OpenAI-compatible endpoint.
That run has not been done.

The Mac rows in the next section were measured on a different task set of the same shape, twelve
questions about a Go source tree outside this repository; that set is not in the repository.

## The three things that mattered

1. **Bound what the model sees.** The 60 000-character cut on every tool result is the single
   largest effect in the table below (67% to 83%). The daemon's budget (`docs/DESIGN.md` §6.4) is
   this rule, kept outside the harness and enforced on every read.
2. **Let it think.** Thinking on cost about 9 s more per task on the sparse 30B and solved three more of the thirty-six.
3. **Demand sourced facts.** One sentence appended to the system prompt, passed with `--rule`:

   ```
   every fact in your answer must appear in a tool result you received; if not, call a tool;
   a grep hit tells you where to read_file; never write likely
   ```

   It took the solved rate to 100% and raised the mean tool calls per task from 1.08 to 1.42: the
   model went and looked instead of guessing. It is an instruction, not a tool; test it separately
   from the context rules.

## Measured

Local model `mlx-community/Qwen3-30B-A3B-4bit` behind `mlx_lm.server` 0.32.2 (mlx 0.32.4) on an
Apple M4 Max, 64 GB, macOS 26.6.2. Twelve read-only questions with known answers over one Go source
tree, three runs each. Measured 2026-11-02 with `toolcalls.py`; the summary rows are the harness's
own output. The task set that produced these rows asked about a tree outside this repository;
`tasks/tree.json` asks the same shape of question about this repository. Its first run is the
Linux row below; the Mac rows on it land with the M1 acceptance run.

| Configuration | Tool calls | Well-formed | Finished | Solved | Steps per task | Seconds per task |
|---|---|---|---|---|---|---|
| thinking off, no cut | 36 | 36/36 | 36/36 | 24/36 (67%) | 2.00 | 1.3 |
| thinking off, 60k result cut | 36 | 36/36 | 36/36 | 30/36 (83%) | 2.00 | 8.6 |
| thinking on, 60k result cut | 39 | 39/39 | 36/36 | 33/36 (92%) | 2.08 | 17.9 |
| thinking on, 60k cut, sourced-facts rule | 51 | 51/51 | 36/36 | 36/36 (100%) | 2.42 | 18.8 |

Memory for the model alone, measured the day before with `mlx_lm` on the same machine: 16.59 GB
peak for the 4-bit sparse 30B, 4.95 GB for an 8B at 4-bit. Context is on top of that.

### Linux, no GPU

The same model file family on a plain cloud CPU box, to show the Mac result is not an Apple-silicon
accident. Measured 2026-11-10 (UTC) with `toolcalls.py` on `tasks/tree.json`, twelve questions about
this repository, three runs each, sourced-facts rule on, thinking on (the server default).

| Where | Server | Model file |
|---|---|---|
| Ubuntu 24.04.5, kernel 7.0.0-1014-aws, c7i.4xlarge (Intel Xeon Platinum 8488C, 16 vCPUs, 30 GB), no GPU | llama.cpp build b12242 prebuilt CPU binary, `--jinja`, 40 960 context, 16 threads | `Qwen/Qwen3-30B-A3B-GGUF` Q4_K_M, 18.6 GB |

| Configuration | Tool calls | Well-formed | Finished | Solved | Steps per task | Seconds per task |
|---|---|---|---|---|---|---|
| thinking on, 60k cut, sourced-facts rule, CPU only | 43 | 43/43 | 36/36 | 35/36 (97%) | 2.19 | 84.9 |

The one miss (t10, third run): two greps for words not in the tree, a read of a file named `README`
that does not exist, a directory listing, then an answer that said a script "appears to" exist
without reading `README.md`. The other two runs of the same question read the file and answered.
That is the failure the rule names, and the rule did not stop it once in 36.

Speed, from the server's own timing lines: about 100 prompt tokens per second once warm, 22
generated tokens per second at short context falling to 9 at four thousand tokens of context. The
model sat at 18 GB resident. The box is an on-demand general-purpose instance at a list price under
a dollar an hour; the whole row, setup included, took 63 minutes of box time.

Two flaws in the row, kept rather than rerun: the tree was the working copy of 2026-11-10, which
temporarily carried a fourth draft decision record (every expected answer is the same in both
trees except t09's count of decision records, three before and four during that run; see above); and the bundle carried macOS `._*` sidecar files into the tree, so `list_dir`
at the root showed 16 entries instead of 8.

### Linux, no GPU, thinking off: directly and through `tided mcp`

The M1 check (M1.3-a2): the same questions, the same model and box, first reading the tree directly
and then through `tided mcp`, with the repository declared as a folder module in its own
`tided.toml`. The harness's three tools map onto TIDED's: list onto the resource list, read onto a
bounded read of one path, grep onto the module grep. Server started with reasoning off. Measured
2026-11-10, 17:20 to 17:49 UTC, M0 binary at commit dd577d3.

| Configuration | Tool calls | Well-formed | Finished | Solved | Steps per task | Seconds per task |
|---|---|---|---|---|---|---|
| direct, thinking off, sourced-facts rule | 57 | 57/57 | 36/36 | 33/36 (92%) | 2.58 | 26.4 |
| through `tided mcp`, first wiring | 36 | 36/36 | 36/36 | 27/36 (75%) | 2.00 | 21.3 |

The first wiring solved fewer, and the three tasks it lost it lost on every pass, which pointed at
the plumbing and not the model. The traces showed three faults on the TIDED side: the grep ignored
the directory argument, so a search scoped to one file returned hits from the whole tree and the
model built an answer from a line in another file; a read of a file that does not exist came back
as a JSON parse error instead of "no such file", which the model could not recover from the way it
does directly; and a no-match grep came back wrapped in a freshness header, which the model took
as a final answer instead of trying again. All three were fixed (commits 55b7c25, a019082: a path
prefix on the server's grep, a clean client, a faster daemon tick) and the run repeated, 18:04 to
18:24 UTC, M0 binary at commit a019082:

| Configuration | Tool calls | Well-formed | Finished | Solved | Steps per task | Seconds per task |
|---|---|---|---|---|---|---|
| through `tided mcp`, fixed wiring | 45 | 45/45 | 36/36 | 33/36 (92%) | 2.25 | 33.5 |

Same solved count as direct, with fewer tool calls, and the three misses are the one task the direct
run also missed twice (the MCP SDK's module path, which this model without thinking reads past in
both arms). That is the M1 check met: the read through TIDED costs the harness nothing in solved
tasks, and every read carried its `fresh_as_of`.

What is not proven: where the crossover is between harness-dominated and model-dominated tasks
(twelve easy questions never found it); what a long task loses to compaction (the context never
filled); the same rows on a smaller model and on a cheaper Mac.

## Run it

```
python3 -m venv harness/.venv && harness/.venv/bin/pip install mlx-lm
harness/.venv/bin/mlx_lm.server --model mlx-community/Qwen3-30B-A3B-4bit --port 8080
python3 harness/toolcalls.py --model mlx-community/Qwen3-30B-A3B-4bit --root . --runs 3 \
  --rule "every fact in your answer must appear in a tool result you received; if not, call a tool; a grep hit tells you where to read_file; never write likely"
python3 harness/toolcalls.py --model mlx-community/Qwen3-30B-A3B-4bit --root . --ask "which phase is current?"
```

On Linux without a GPU, the same loop against llama.cpp's server (the prebuilt CPU binary from its
releases page and the GGUF from the model's own repository):

```
./llama-server -m Qwen3-30B-A3B-Q4_K_M.gguf --jinja -c 40960 -t 16 --port 8080 --alias Qwen3-30B-A3B-Q4_K_M
python3 harness/toolcalls.py --model Qwen3-30B-A3B-Q4_K_M --root . --runs 3 --label linux-cpu \
  --rule "every fact in your answer must appear in a tool result you received; if not, call a tool; a grep hit tells you where to read_file; never write likely"
```

Any server that speaks `POST /v1/chat/completions` with `tools` works; `--url` points at it. Rows
append to `harness/results/` (ignored by git); the summary line is what goes in a table.

## Adapting your own harness and plugging in skills

The starter loop is intentionally minimal. To attach your own agent skills, external drivers, or
formula policy gates:

- **Small-model grounding method:** see [docs/user/grounded-small-models.md](../docs/user/grounded-small-models.md)
  for the four-step open method and copy-paste commands to reproduce the stale-memory trap vs.
  bounded `tided mcp` reads.
- **Skills:** see [examples/crawler-core-template/skills/template-skill.md](../examples/crawler-core-template/skills/template-skill.md)
  and [docs/user/extending.md](../docs/user/extending.md) for wiring agent skills over `tided mcp`
  (`tided_list`, `tided_read`, `tided_grep`) and `tided features`.
- **Drivers & modes:** see [examples/crawler-core-template/](../examples/crawler-core-template/) and
  [docs/design/pluggable-drivers.md](../docs/design/pluggable-drivers.md).
- **Policy gates:** see [examples/policy-gate/](../examples/policy-gate/) and
  [docs/design/formula-policy-gates.md](../docs/design/formula-policy-gates.md).
