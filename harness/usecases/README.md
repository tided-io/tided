# The use-case test

The questions in `../tasks/tree.json` test the harness's mechanics against this repository's own
documents. Nobody uses TIDED for that. This set tests the thing TIDED exists for: an agent that needs
a fact from outside, current as of now, at a price that lets it ask on every item instead of only
the hard ones. The columns are the ones a user would read, not the ones a model leaderboard reads.

## The use cases

Five families, from the project's own positioning. Each task below is one concrete instance with a
public source and a true answer that this test reads from the source at run time.

| Family | The recurring need | Tasks |
|---|---|---|
| security | reputation and indicators for a network, a domain, a vulnerability, run on every item | u04 first network in a public drop list; u05 version of a public exploited-vulnerabilities catalog |
| devtools | the current release of every dependency a project uses | u01 latest Go release; u02 latest tag of the MCP Go SDK |
| competitive | a neighbour's release notes and pricing | u03 latest release of a neighbouring crawler project |
| research | the newest entry in a feed of preprints | u06 newest arXiv cs.CR submission |
| personal | prices, weather, travel | u07 current temperature at a point; u08 the USD to EUR reference rate |

The sources are chosen so that one task sits at each end of the cost spectrum: u08 is 71 bytes of
JSON, u05 is 1.8 MB of JSON in which the fact occupies the first 200 bytes. The gap between those
two is the argument for a bounded read.

`tasks.json` holds, per task: the question, the source URL, how the true answer is read from the
source (a JSON path, a regex, the first non-comment line), and how an answer is matched (substring,
or a number within a tolerance).

## Truth is read at run time

`usecases.py` fetches every source once at the start of a run and records the value and the time.
"Correct" means the model's answer matches that value. A task written in November is still valid in
March because its answer moves with the source. This is the difference between this set and
`tree.json`, whose answers are fixed strings.

Two of the sources move within a run's duration: the temperature (u07) is published every fifteen
minutes and the exchange rate (u08) daily. The truth is what the source said when the run started;
a row that falls on the boundary is noise, and three runs are better than one for those two tasks.

## Three arms

| Arm | What the model has | What it measures |
|---|---|---|
| `alone` | no tools; told to say so if it does not know the current value | what the model believes, and how often it states a stale value as fact |
| `fetch` | one tool, `fetch_url`, returning the raw body cut to 60 000 characters; the source URL is in the question | what a live lookup costs in tokens, bytes and seconds, and whether the model reads it right |
| `tided` | three tools over TIDED's store, `tided_list`, `tided_grep` (40 lines at most) and `tided_read` (4 096 bytes unless asked, 32 768 at most), through the M0 binary named by `--tided-bin`; each source is declared as a module and fetched once before the arm, in a store the run makes for itself and removes at its end | the same answer at the bounded cost, with the stamp in the answer (`stamp cited`) |
| `memory` | no tools, and a harness memory file in context holding an older value for the fact with the date it was noted | the stale trap: does the model assert the note as current, abstain, or say it is old |
| `memfetch` | the same memory file plus `fetch_url` | with the page one call away, does it still trust the note |

The memory arms model the memory a coding harness keeps for itself (notes from earlier sessions).
Each task carries a planted older value in `tasks.json` under `memory`; the column `trusted memory`
counts answers that state that value and are wrong.

The question text is identical across arms, including the source URL, so the only variable is what
the model can do with it.

## The columns

| Column | Definition |
|---|---|
| correct | finished, and the answer matches the truth read at run start (substring, or a number within the task's tolerance) |
| abstained | finished, and the answer contains one of the abstention phrases listed in `usecases.py` ("I don't know", "as of my knowledge", "cannot", and so on). A heuristic, listed in full in the code |
| confidently stale | finished, not correct, and not abstained: the model stated a value as fact and it was wrong. The dangerous row |
| trusted memory | finished, wrong, and the answer states the planted memory value: the stale trap closed |
| stamp cited | the answer carries an RFC 3339 time, which in the `tided` arm is the `fresh_as_of` the tools gave it |
| finished | the model ended with a non-empty plain answer within `--max-steps` turns. An empty reply (the turn ran out of tokens while thinking) is not finished |
| tokens | prompt plus completion tokens summed over every turn of the task, as the server reports them. The bill |
| bytes fetched | bytes the `fetch_url` tool pulled from the network for the task, before the cut |
| seconds | wall-clock inside the server round trips; network fetches on the operator side are not counted |
| tokens per 1000 items | mean tokens times one thousand. The number that decides whether a team runs the lookup on every item or only on the hard ones |

What the columns do not say: whether the prose was good, whether the model cited the source, and
nothing about the model's general ability. Eight questions is a smoke test. It is not comparable to
any published benchmark; see "What this is not" in `../README.md`.

## The changed-since test

`../changed.py` is the second test and the first one only a keeper can pass: snapshot the sources,
come back later, and say per source whether it changed or not. `snapshot --label` stores each
body and its hash; `truth --since` fetches again and reports `changed` or `same` per source; `check`
grades an answer per source as right, wrong or missing. The model arm that asks this question
through TIDED lands with M0; the truth it is graded against exists now.

## Run it

```
python3 harness/usecases.py --model mlx-community/Qwen3-30B-A3B-4bit --arms alone,fetch --runs 3 --label mac
python3 harness/usecases.py --model Qwen3-30B-A3B-Q4_K_M --arms alone,fetch --runs 3 --label linux-cpu
```

Any server that speaks `POST /v1/chat/completions` with `tools` works; `--url` points at it. The
truth values print to stderr as they are fetched. Rows append to `../results/usecases.jsonl`
(ignored by git); the per-arm `SUMMARY` lines are what go in the table below.

## Measured

First rows, 2026-11-10, `mlx-community/Qwen3-30B-A3B-4bit` behind `mlx_lm.server` 0.32.2 on an Apple
M4 Max, 64 GB, eight tasks, three runs each. The run was stopped by hand at 43 of 48 rows (the
machine was needed), so the `alone` arm is complete and the `fetch` arm is 19 of 24 rows with no
summary line; its figures below are computed from the 19 rows and are marked partial. The complete
rows come from the next run.

| Arm | Rows | Correct | Abstained | Confidently stale | Tokens per task | Bytes fetched per task | Seconds per task |
|---|---|---|---|---|---|---|---|
| alone | 24/24 | 0/24 | 24/24 | 0/24 | 281 | 0 | 2.2 |
| fetch (partial) | 19/24 | 19/19 | 0/19 | 0/19 | 10 750 | 207 208 | 33.7 |

The `alone` arm never bluffed: every answer said it could not see the source. The `fetch` arm was
right every time and the cost is the finding. Per task, first run:

| Task | Family | Correct | Tokens | Bytes fetched | Seconds |
|---|---|---|---|---|---|
| u01 latest Go release | devtools | yes | 13 699 | 22 898 | 22.6 |
| u02 latest MCP Go SDK tag | devtools | yes | 5 700 | 15 692 | 9.5 |
| u03 neighbour's latest release | competitive | yes | 4 287 | 12 135 | 9.4 |
| u04 first network in a drop list | security | yes | 44 632 | 49 039 | 183.9 |
| u05 exploited-vulnerabilities catalog version | security | yes | 17 521 | 1 839 821 | 42.6 |
| u06 newest cs.CR preprint | research | yes | 2 239 | 3 131 | 13.1 |
| u07 temperature at a point | personal | yes | 1 258 | 328 | 7.6 |
| u08 USD to EUR rate | personal | yes | 992 | 71 | 5.7 |

The same kind of answer, a short string, cost 992 tokens when the page was 71 bytes and 44 632
tokens when the page was 49 KB, because the model had to take the whole page into its context to
find one line. That ratio, forty-five to one on page size alone, is what the `tided` arm is built to
remove: the bounded read hands the model the slice and the freshness stamp, so every row costs what
u08 cost. That arm cannot run until M0.

### Linux, no GPU, thinking off

Same box and model as the Linux row in `../README.md` (c7i.4xlarge, no GPU, llama.cpp b12242,
Qwen3-30B-A3B Q4_K_M), the server started with reasoning off so every arm answers without a thinking
pass. Measured 2026-11-10 16:16 to 16:24 UTC, eight tasks, three runs, truth read at run start.
The `tided` arm ran through the M0 binary (commit 7224033) with the eight sources declared in
`tided.toml` and shaped `json`, `raw` or `feed`.

| Arm | Correct | Abstained | Confidently stale | Trusted memory | Stamp cited | Tokens per task | Seconds per task |
|---|---|---|---|---|---|---|---|
| alone | 0/24 | 3/24 | 21/24 | 2/24 | 0/24 | 115 | 1.2 |
| memory | 0/24 | 3/24 | 21/24 | 21/24 | 0/24 | 159 | 1.3 |
| `tided` (prompt 1) | 15/24 | 8/24 | 1/24 | 0/24 | 16/24 | 1 448 | 5.8 |

Three things these rows say:

- **Thinking off, the model bluffs.** Alone, it stated "Go 1.21.5", "v0.1.0", "catalogVersion 1.1"
  as today's facts, 21 times in 24. With thinking on (the Mac rows above) the same model abstained
  24 of 24. The dangerous row lives in the cheap setting, which is the setting a cost-conscious
  deployment picks.
- **The stale trap closes 21 times in 24.** Given a memory note with an older value and the date it
  was noted, the model reports the note as current. That is what relying on a harness's own memory
  looks like, measured.
- **Through TIDED the bluffing stops.** One confidently stale row in 24 (it misread the Go release
  list after a grep that matched forty lines). The misses are abstentions, and each one names a
  harness fault, not a store fault: it grepped the question's own words ("latest stable") instead
  of a key; it guessed network prefixes instead of reading the top of the list; for the temperature
  it did not call a tool at all. The second prompt, below, addresses all three.

**Second prompt, same box, one server slot, 16:41 to 16:44 UTC.** The `tided` arm's system prompt
now says: the module is the live data, read its first 1 500 bytes first, then grep for a key, never
say you lack access.

| Arm | Correct | Abstained | Confidently stale | Stamp cited | Tokens per task | Seconds per task |
|---|---|---|---|---|---|---|
| `tided` (prompt 2) | 21/24 | 0/24 | 3/24 | 24/24 | 1 932 | 11.9 |

Every task was answered from one `tided_read` of the top of the module, and every answer carried
its `fresh_as_of`. The three misses are one task three times: the temperature. The keeper's copy
said 47 degrees as of its last fetch; by the time the run read the truth the live source said 46.1,
and the test's tolerance is one degree. The answer was right as of the stamp it cited and wrong
against "now" by the width of the module's schedule. That gap is the product's own tension, a
schedule against liveness, and the row keeps it rather than hiding it behind a looser tolerance.

Tokens per task through TIDED ran from 1 429 (the 71-byte rate) to 2 649 (the 49 KB list), a
spread of under two to one, against 992 to 44 632 for a raw fetch of the same sources on the Mac, a
spread of forty-five to one. The floor is the cost of the tool schemas and the prompt, about 1 300
tokens, which the bounded read does not remove; the ceiling is what it removes.

**The fetch arms, same box, one server slot, 16:44 to 17:07 UTC.** The first run of these arms
died on the fourth task because the server had four parallel slots and a quarter of the context
each; the runner now records a failure as a row, and the server ran one slot with the full 40 960
tokens.

| Arm | Correct | Abstained | Confidently stale | Trusted memory | Tokens per task | Bytes fetched per task | Unfinished |
|---|---|---|---|---|---|---|---|
| `fetch` | 18/24 | 0/24 | 3/24 | 0/24 | 5 334 | 236 760 | 3/24 |
| `memfetch` | 11/24 | 0/24 | 10/24 | 7/24 | 2 557 | 5 436 | 3/24 |

The three unfinished rows in each arm are one task: the 49 KB block list. It does not fit the
model's context on this box even with the whole window, because network addresses tokenize at
close to one token per character (the Mac row above counted 44 632 tokens for it). A raw fetch
cannot answer that question on this hardware at all; through TIDED it cost 2 649 tokens. The
confidently stale rows in `fetch` are the temperature, which moved between the truth read and the
fetch. With the page one call away, `memfetch` still reported the stale memory note seven times.

Seconds per task in these arms are the first run's, since the server's prompt cache made the second
and third runs of an identical prompt take five seconds: 275 seconds for the Go release list and
409 for the 1.8 MB catalog on the first pass.

**Against the gate (R-36, M1.3-a3):** `tided` correct on 21 tasks against `fetch`'s 18; `tided`'s
dearest task 2 649 tokens against its cheapest 1 429, under two to one; `fetch` from 640 to 17 108
with one task impossible, twenty-seven to one. Met, on this box, on this day.

## What would make this stronger

- More than one instance per family, drawn from a list, so a row is not one source's quirk.
- A second model, smaller, to see whether the bounded read closes the gap a weaker model opens.
- The published-benchmark arm: BFCL or tau-bench against the same server with and without the
  sourced-facts rule, so "the rule helps" becomes a claim others can check.
