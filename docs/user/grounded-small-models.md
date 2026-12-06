# Grounding Small Local Models with TIDED

Most agent failures on live or changing facts are not weight failures — they are context failures.
When a model answers from training memory or a stale session note, it either guesses old values or
wastes tens of thousands of tokens reading an entire raw page to extract one line.

This guide documents TIDED's open-source method for making a small, local, or fast-tier model
answer accurately on moving external facts without changing model weights, fine-tuning, or relying
on a cloud frontier model.

<!-- markframe:block:sec-trap:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="../../brand/readme/grounded/section-sec-trap.svg"/><source media="(prefers-color-scheme: light)" srcset="../../brand/readme/grounded/section-sec-trap-light.svg"/><img src="../../brand/readme/grounded/section-sec-trap.svg" width="100%" alt="01 -- Why Model Memory Fails on Moving Facts"/></picture>
</p>
<!-- markframe:block:sec-trap:end -->

In [harness/usecases/README.md](../../harness/usecases/README.md), the same local model
(`Qwen3-30B-A3B` Q4_K_M on a CPU-only cloud box, reasoning off) ran eight live external-fact tasks
across three runs (`24` rows per arm) with truth read from the live source at run start:

<!-- markframe:block:trap-matrix:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="../../brand/readme/grounded/table-trap-matrix.svg"/><source media="(prefers-color-scheme: light)" srcset="../../brand/readme/grounded/table-trap-matrix-light.svg"/><img src="../../brand/readme/grounded/table-trap-matrix.svg" width="100%" alt="TABLE 1 — STALE-MEMORY TRAP VS. TIDED MCP (HARNESS/USECASES, CPU-ONLY LINUX, THINKING OFF)"/></picture>
</p>

<details>
<summary>Copy as Markdown</summary>

| Arm | Correct | Stale Trust | Stamped | Tokens / Task |
| :--- | ---: | ---: | ---: | ---: |
| `alone` | `0/24` | `2/24` | `0/24` | `115` |
| `memory` | `0/24` | `21/24` | `0/24` | `159` |
| `memfetch` | `11/24` | `7/24` | `0/24` | `2,557` |
| `fetch` | `18/24` | `0/24` | `0/24` | `5,334` |
| `TIDED` | `21/24` | `0/24` | `24/24` | `1,932` |

<sub>TABLE 1 — STALE-MEMORY TRAP VS. TIDED MCP (HARNESS/USECASES, CPU-ONLY LINUX, THINKING OFF)</sub>

</details>
<!-- markframe:block:trap-matrix:end -->

Three measured outcomes drive the method below:

1. **Stale memory overrides live access.** Given a dated note in context (`memory`), the model
   asserted the stale value as current `21/24` times. Even with live `fetch_url` one tool call away
   (`memfetch`), it still trusted the stale note `7/24` times.
2. **Raw fetching breaks small context budgets.** The `49 KB` network drop list tokenized past the
   server's context window (`3/24` unfinished in both `fetch` and `memfetch`). Across the task set,
   raw fetch cost spread `45:1` on Mac (`992` to `44,632` tokens) and `27:1` on Linux (`640` to
   `17,108` with one task impossible).
3. **Bounded keeper reads flatten cost and stop bluffing.** Through `tided mcp`, token cost stayed
   inside a `<2:1` band (`1,429` to `2,649` tokens/task), every answer carried `fresh_as_of`
   (`24/24`), and the only three misses were a 15-minute temperature source that shifted between the
   keeper's scheduled fetch and the live truth read.

## The four-step open method

<!-- markframe:block:method-flow:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="../../brand/readme/grounded/diagram-method-flow.svg"/><source media="(prefers-color-scheme: light)" srcset="../../brand/readme/grounded/diagram-method-flow-light.svg"/><img src="../../brand/readme/grounded/diagram-method-flow.svg" width="100%" alt="THE FOUR-STEP OPEN GROUNDING METHOD -- 01 SHAPE → 02 BOUND → 03 ENFORCE → 04 SOURCE"/></picture>
</p>
<!-- markframe:block:method-flow:end -->

### 1. Keep sources current and shaped outside the model

Declare every dependency in `tided.toml` with an explicit `schedule`, `shape`, and optional
`parsers` / `capture` mode ([extending.md](extending.md)). The keeper daemon fetches on schedule
inside an isolated `tided fetch-worker` subprocess, strips HTML5 boilerplate, and stores only new
versions when shaped content changes.

Do not ask a small model to parse raw HTML noise, track crawl schedules, or guess whether a source
moved since yesterday. Let the keeper compute `fresh_as_of`, `changed_since`, and `sha256` in
deterministic code.

### 2. Bound every slice that enters context

Set explicit `[budget]` ceilings (`bytes_per_read`, `tokens_per_read`, `tokens_per_day`) in
`tided.toml` and connect the model exclusively through `tided mcp` (`tided_list`, `tided_grep`,
`tided_read`).

In [harness/README.md](../../harness/README.md), cutting every tool result to a bounded slice was
the single largest jump on the 12-question repository check (`mlx-community/Qwen3-30B-A3B-4bit` on
Apple Silicon, three runs each):

<!-- markframe:block:ablation-booktabs:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="../../brand/readme/grounded/table-ablation-booktabs.svg"/><source media="(prefers-color-scheme: light)" srcset="../../brand/readme/grounded/table-ablation-booktabs-light.svg"/><img src="../../brand/readme/grounded/table-ablation-booktabs.svg" width="100%" alt="TABLE 2 — CONTROLLED HARNESS ABLATION (APPLE SILICON, QWEN3-30B-A3B-4BIT, 36 RUNS EACH)"/></picture>
</p>

<details>
<summary>Copy as Markdown</summary>

| Harness Configuration | Calls | Solved | Steps / Task |
| :--- | ---: | ---: | ---: |
| Thinking off, unbounded tool results | `36` | `24/36 (67%)` | `2.00` |
| Thinking off, bounded 60k cut | `36` | `30/36 (83%)` | `2.00` |
| Thinking on, bounded 60k cut | `39` | `33/36 (92%)` | `2.08` |
| **Thinking on, bounded cut + sourced-facts rule** | `51` | `36/36 (100%)` | `2.42` |

<sub>TABLE 2 — CONTROLLED HARNESS ABLATION (APPLE SILICON, QWEN3-30B-A3B-4BIT, 36 RUNS EACH)</sub>

</details>
<!-- markframe:block:ablation-booktabs:end -->

The same loop with the sourced-facts rule ran `35/36` (`97%`) on a CPU-only Linux host with no GPU.

### 3. Enforce freshness, missingness, and abstention outside the prompt

Prompts alone cannot guarantee honesty when evidence is missing or out of date. Keep mechanical
checks in deterministic tooling:

- **Freshness and staleness envelopes:** every `tided_read` returns `fresh_as_of`, `changed_since`,
  `stale`, `sha256`, `source`, `content_type`, and `truncated`. Treat `stale: true` or
  `versions: 0` as a hard stop, not an invitation to extrapolate.
- **Budget refusals:** when `tided_read` or `tided_grep` hits `tokens_per_day` (`R-15`), it returns
  a refusal rather than silently dropping evidence.
- **Deterministic 3-valued policy gates:** export stored captures with `tided features` (disabled
  or unobserved lenses export JSON `null`, never fabricated `"0"`) and evaluate coverage or
  escalation rules with `tided gate -graph <policy>`
  ([examples/policy-gate/](../../examples/policy-gate/),
  [docs/design/formula-policy-gates.md](../design/formula-policy-gates.md)).

### 4. Require sourced facts in the agent skill or harness loop

Attach [examples/crawler-core-template/skills/template-skill.md](../../examples/crawler-core-template/skills/template-skill.md)
(or pass `--rule` in `harness/toolcalls.py`):

```text
every fact in your answer must appear in a tool result you received; if not, call a tool;
a grep hit tells you where to read_file; never write likely
```

In the measured Mac runs above, adding that rule raised mean tool calls from `1.08` to `1.42` per
task and closed the remaining gap from `92%` (`33/36`) to `100%` (`36/36`): when a grep hit was
ambiguous, the model called `read` instead of guessing.

Treat thinking/reasoning mode as an explicit latency-versus-abstention choice: with thinking off and
no tools, the tested model bluffed `21/24` times; with thinking on and no tools, it abstained
`24/24` times (`harness/usecases/README.md`).

## Reproduce it on your own machine

Any local or remote server exposing OpenAI-compatible `POST /v1/chat/completions` with `tools`
works (`mlx_lm.server`, `llama-server`, Ollama, vLLM).

<!-- markframe:block:repro-terminal:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="../../brand/readme/grounded/code-repro-terminal.svg"/><source media="(prefers-color-scheme: light)" srcset="../../brand/readme/grounded/code-repro-terminal-light.svg"/><img src="../../brand/readme/grounded/code-repro-terminal.svg" width="100%" alt="SESSION 1 — COPY-PASTE EVALUATION LOOP AGAINST ANY OPENAI-COMPATIBLE LOCAL SERVER"/></picture>
</p>

<details>
<summary>Copy runnable commands</summary>

```bash
CGO_ENABLED=0 go build -o ./tided ./cmd/tided
python3 harness/usecases.py --model <id> --tided-bin ./tided --arms memory,memfetch,tided
```

</details>
<!-- markframe:block:repro-terminal:end -->

1. **Build TIDED:**

   ```sh
   CGO_ENABLED=0 go build -o ./tided ./cmd/tided
   ```

2. **Reproduce bounded-read discipline (`toolcalls.py`):**

   ```sh
   python3 harness/toolcalls.py \
     --url http://127.0.0.1:8080 \
     --model <your-model-id> \
     --root . \
     --via-tided ./tided \
     --runs 3 \
     --rule "every fact in your answer must appear in a tool result you received; if not, call a tool; a grep hit tells you where to read_file; never write likely"
   ```

3. **Reproduce the stale-memory trap vs. TIDED (`usecases.py`):**

   ```sh
   python3 harness/usecases.py \
     --url http://127.0.0.1:8080 \
     --model <your-model-id> \
     --tided-bin ./tided \
     --arms memory,memfetch,tided \
     --runs 3
   ```

4. **Check deterministic change-since truth (`changed.py`):**

   ```sh
   python3 harness/changed.py snapshot --label t0 --manifest harness/usecases/tided.toml
   # later:
   python3 harness/changed.py truth --since t0 --manifest harness/usecases/tided.toml
   ```

Full traces write to `harness/results/` (gitignored) so every solved/missed row can be inspected
directly instead of trusting aggregate scores.

## Scope and honest limits

- **Not a general model leaderboard.** Twelve repository questions and eight external-fact tasks
  measure harness grounding mechanics, not general reasoning benchmarks (BFCL, tau-bench,
  SWE-bench).
- **Single model family measured so far.** The recorded tables in `harness/README.md` and
  `harness/usecases/README.md` cover `Qwen3-30B-A3B` (4-bit MLX on macOS and Q4_K_M on CPU-only
  Linux). Smaller checkpoints and other model families should be measured against the same control
  before generalizing.
- **Schedule lag vs. liveness remains real.** A keeper answers accurately *as of `fresh_as_of`*; a
  source moving faster than its configured `schedule` will differ from "now" by up to one schedule
  window.
- **Open-core boundary ([DR-003](../decisions/DR-003-open-source-scope-and-contracts.md)).** This
  repository ships the open keeper, bounded MCP read surface, `tided features` / `tided gate`
  contracts, skill template, and reproducible evaluation scripts. Multi-agent orchestrators,
  domain-specific brief compilers, and curated source packs live outside `tided-io/tided` and
  attach over those same wire contracts.
