# Fetch Outcome States and Source Health

> Status: the outcomes and the silence signal are built; the health record is not. Proposed by
> `@kitsumiko` in #8 on 2026-12-19; the sections below are the proposal as it was written, and their
> "today" is that day.
>
> - **Built:** the outcomes of § 3.1 with `status`, `reason` and `retry_after_s`, in M2.10 as
>   specified in [typed-fetch-results.md](typed-fetch-results.md). What § 3.1 calls `changed` is
>   `fetched` there, and `incomplete` stands beside it, for a page that came without its text.
>   `silent` in reads and in `tided features`. After a 404 or 410 of a module, `relocation_hint` in `tided status -json`: the
>   likeliest new address, as a proposal.
> - **Built differently:** `expected_cadence` and `silence_factor` belong to `[module.freshness]`, and
>   the factor is 2 unless it is set
>   ([Kept Sources](../user/kept-sources.md#a-source-that-publishes-at-set-times)).
> - **Not built:** the health record of § 3.2, so what a source did before its last good check is not
>   kept. A cadence learned from history, the derived `health.state`, `silent` in `tided_list` and
>   `tided status`, and the `terms` keys.
>
> Extends DESIGN.md §6.2 (read envelope), §6.3 (`tided status`) and §6.5 (store). Builds on the
> worker wire contract in [pluggable-drivers.md](pluggable-drivers.md) and the discovery relocation
> flow in [discovery.md](discovery.md). Request backoff and `Retry-After` handling are being proposed
> separately as a small fix and are out of scope here; this document defines the vocabulary that fix
> and any later scheduler can consume. Follows [DR-001](../decisions/DR-001-independent-and-clean-room.md)
> and [DR-003](../decisions/DR-003-open-source-scope-and-contracts.md).

## 1. Problem

A consumer of kept content must be able to tell "the source did not change" from "TIDED could not
find out". Today the two can look alike in several places.

- `fetchOne` and `fetchDue` (`cmd/tided/main.go`) reduce every failure to an `error` and call
  `store.RecordAttempt`, which appends `"<time> <message>"` to `State.Errors` (last five). The HTTP
  status is only a substring of that message (`fetchInternal` in `internal/fetch/fetch.go` formats
  `"%s: status %d"`). `WorkerResponse` carries only a free-text `error`. There is no machine-readable
  class, so a rate limit (`429`) and a gone page (`410`) are indistinguishable without parsing strings.
- A successful poll clears `State.Errors` (`PutFilesWithValidators`, `TouchNotModified`). After the
  next success, the fact that the source failed for two days is gone from `state.json`.
- `store.Stale` returns true when any error is recorded or `LastSuccess` is older than `Schedule`. One
  boolean covers "we have not verified this lately" and "the source is down" and "the source says it is
  forbidden", which call for different consumer behaviour.
- A `304 Not Modified` and a stored identical body both appear to a consumer as "same". That is
  correct, but it is positive verification, and the envelope does not say how many polls verified it.
- A source that quietly stopped publishing (a feed that last had an item eight months ago) reports
  `stale: false` as long as the keeper keeps polling successfully. The module is healthy; the source
  is silent. Nothing today flags that silence relative to how often the source normally publishes.
- Robots refusals (`checkRobots` returns `"disallowed by robots.txt"`) and the `RobotsOutcome*` values
  in `internal/fetch/fetch.go` exist, but their results are not retained as state.

Use cases: an agent watching many small municipal notice pages, where each page is quiet most weeks and
a 403 after a site redesign must not read as "no new notices"; a research agent consuming a publisher's
feed, where a silent three-month gap is either news or an outage and the agent should be told which.

## 2. Goals and non-goals

Goals:

- A closed set of per-attempt outcomes, recorded as data, never inferred from strings.
- A rule that a failure can never be presented as "unchanged".
- A per-source health record that survives the next success.
- A cadence-aware "silent for longer than expected" signal in `tided status`, `tided_list` and the
  read envelope, separate from `stale`.

Non-goals:

- Retry timing, backoff curves and jitter (separate small fix). This document only says which
  failures are retryable.
- Automatic relocation. Permanent not-found outcomes hand off to the existing discovery flow; nothing
  new is fetched by this proposal.
- Legal judgements. The terms field below records the operator's declaration; TIDED does not read or
  interpret terms of service.
- Changing how many versions are stored or when (R-21 stays).

## 3. Proposed shape

### 3.1 Outcome states

Each attempt ends in exactly one outcome:

| Outcome | Meaning | Stores a version? | Counts as verification? |
|---|---|---|---|
| `changed` | fetched, new content hash | yes | yes |
| `unchanged` | fetched with same hash, or HTTP 304 against a validator the keeper sent | no | yes |
| `failed_retryable` | transient: HTTP 408, 425, 429, 5xx (RFC 9110 sections 15.5.9, 15.5.26, 15.5.30, 15.6), timeouts, connection reset, DNS failure, truncated body | no | no |
| `failed_permanent` | HTTP 401, 403, 404, 410, 451; robots disallow; redirect to a different origin or scheme downgrade (already refused in `fetchInternal`) | no | no |
| `failed_config` | local cause the operator controls: `errored: no browser` (R-20), `bytes_per_fetch` exceeded, invalid driver slug, disallowed Crawl-delay | no | no |

Only `changed` and `unchanged` move `fresh_as_of` (as today). `failed_*` never do. Anything the
classifier cannot place is `failed_retryable` with `reason = "unclassified"`, so unknown failures
surface in health and are never silently treated as success.

The classifier lives with the worker, next to the status code it already sees: `doOnce` returns the
status and headers, `fetchInternal` returns the error. A typed error (`fetch.FetchError{Class,
Status, Reason}`, comparable with `errors.As`) replaces string formatting at the same sites, and
`WorkerResponse` gains additive fields `outcome`, `status` and `reason` so external drivers speak the
same vocabulary. A response with a non-empty `error` and no `outcome` is read as
`failed_retryable` for compatibility.

### 3.2 Health record

`state.json` gains an additive `health` object (in `store.State`), updated by every attempt:

```json
{
  "health": {
    "last_outcome": "failed_retryable",
    "last_outcome_at": "2026-11-08T14:00:12Z",
    "last_status": 503,
    "last_verified": "2026-11-06T09:00:05Z",
    "consecutive_failures": 3,
    "first_failure_at": "2026-11-07T09:00:06Z",
    "last_failure_class": "failed_retryable",
    "robots": { "status": "allowed", "checked_at": "2026-11-08T08:00:00Z", "http_status": 200 },
    "terms": { "status": "reviewed", "reviewed_at": "2026-10-01" },
    "cadence": { "observed_gap": "26h", "samples": 14 }
  }
}
```

- `last_verified` equals today's `LastSuccess`; keeping a distinct name documents that it includes
  `unchanged`.
- `consecutive_failures` resets only on `changed` or `unchanged`. The failure history that
  `RecordAttempt` clears on success is retained here as counters and timestamps (the detailed
  `Errors` list can keep its current last-five behaviour).
- `robots.status` is `allowed`, `disallowed`, `unreachable` or `unknown`, taken from the robots entry
  `ensureRobotsEntry` already builds (`RobotsOutcome*`, HTTP status).
- `terms.status` is declared in the manifest (3.5): `unknown` (default), `reviewed` or `restricted`.
  `restricted` never changes fetch behaviour on its own; it is surfaced so an operator or a consumer
  can decide. TIDED does not infer terms from page text.

### 3.3 Silent-longer-than-expected

Define, per module, an expected publishing cadence `expected_gap`:

1. the manifest value `expected_cadence` when set (a Go duration), else
2. a robust estimate from stored history: the median gap between consecutive `changed` versions over
   the last N (default 8) versions, recorded in `health.cadence`, else
3. unknown, in which case no silence signal is produced.

A module is `silent` when it was recently verified (`now - last_verified <= 2 * schedule`) and
`now - changed_since > silence_factor * expected_gap` (default factor 3). `silent` is explicitly not
`stale`: the keeper is doing its job and the source is quiet. A module that cannot be verified is
`failing`, not `silent`.

Derived `health.state`: `ok`, `degraded` (1 or 2 consecutive retryable failures), `failing` (3 or more
retryable failures, or `last_verified` older than `2 * schedule`), `blocked` (permanent or robots), `config`, `silent`.
Priority when several apply: `blocked`, `failing`, `config`, `degraded`, `silent`, `ok`.

### 3.4 Surfaces

- `Envelope` (`internal/envelope/envelope.go`): `health` (the derived state), `last_outcome`,
  `consecutive_failures`, `last_verified`, and `stale_reason` (`errors`, `overdue`, `never_fetched`) so a
  reader sees why `stale` is true. `stale` keeps its definition.
- `tided_list` (`internal/mcpserver/server.go`): append `health=<state>` and `last_outcome=<outcome>`
  to each line; a silent module also prints `silent_for=<duration>`.
- `tided status` / `StatusEntry` (`cmd/tided/status.go`): new columns and JSON keys with the same
  names; the example in DESIGN.md §6.3 shows `STALE` plus "3 errors: 429 from host"; the same row
  would read `failing  failed_retryable(429) x3`.
- Permanent `404`/`410` outcomes add a pointer `hint = "tided discover -mode relocate -module <name>"` to the health
  record, tying the result to the existing relocation flow in [discovery.md](discovery.md).

### 3.5 Manifest keys (all optional)

```toml
[[module]]
name = "notices"
source = "https://example.org/notices/"
schedule = "6h"
expected_cadence = "7d"       # when the source normally publishes; enables the silence signal
silence_factor = 3            # multiples of expected_cadence before "silent"
terms = "reviewed"            # unknown | reviewed | restricted
terms_url = "https://example.org/terms"
terms_reviewed = "2026-10-01"
```

Today only `module.news.*` rejects unknown keys (`internal/manifest/manifest.go`); these keys are
validated at `Apply` for type and range.

## 4. Compatibility and migration

- All envelope, status and `state.json` additions are additive. Existing readers that ignore unknown
  keys work unchanged. `stale` and `errors` keep their current meaning.
- A module without `health` in `state.json` reports `health: ok` only if `LastSuccess` is non-zero and
  there are no errors; otherwise `unknown`. No migration step; history accumulates from the first
  attempt after upgrade.
- `consecutive_failures` starts at the count of entries in `State.Errors` for the first run.
- The wire change is the additive response keys in 3.1. Older workers that return only `error` are
  mapped to `failed_retryable`; the keeper never promotes an unknown failure to permanent.
- Scheduling is untouched: `fetchDue` still re-attempts any stale module each pass. The separate
  backoff fix can read `health.last_failure_class` and `consecutive_failures`.

## 5. Test plan

- Table test for the classifier: 200, 304, 301 loop, 401, 403, 404, 408, 410, 425, 429, 451, 500, 502,
  503, 504, timeout, reset, DNS error, oversize body, robots disallow, no browser; each yields the
  expected outcome and class.
- Store tests: failure then success keeps `first_failure_at` history only as designed; success resets
  `consecutive_failures`; `unchanged` and 304 both count as verification and neither touches versions;
  the invariant that a failure never advances `fresh_as_of` (extend `internal/store/store_test.go`).
- `httptest` fixtures for each status (as in `internal/fetch/fetch_test.go`), including a server that
  alternates 503 then 200, and a feed whose newest item is months old while polls succeed.
- Silence tests with a fake clock (the client already has a `now()` hook): cadence from the median of
  stored gaps; manifest override; no signal with fewer than three versions; `failing` outranks `silent`.
- Envelope and status golden tests for each derived state; `tided_list` line format test.
- Worker contract test: an external driver returning only `error` is classified `failed_retryable`;
  one returning `outcome: "failed_permanent"` is honoured.
- An acceptance script modelled on `hack/acceptance/m2.sh`; registered in `phases.json` on
  implementation.

## 6. Alternatives considered

- **Parse the existing error strings.** Fragile, and drivers phrase errors freely. Rejected.
- **Add only a boolean `source_down`.** Cannot separate retryable from permanent, which is the
  distinction that drives both consumer behaviour and backoff.
- **Fold silence into `stale`.** Breaks the useful reading of `stale` ("our checks are behind") and
  would make a healthy quiet source look broken.
- **Learn cadence with a model.** The median gap is deterministic, explainable and testable; anything
  richer belongs outside the open core (DR-003).
- **Infer terms status from page text.** Out of scope and error-prone; the operator declares it.

## 7. Open questions for the maintainer

1. Should `404` stay `failed_permanent`, given sources that briefly 404 during deploys? An alternative
   is `failed_permanent` only after N consecutive 404s, with the first reported as retryable.
2. Is 401/403 always permanent? Some origins return 403 to rate-limit; a `403` retry class could be
   configurable per module.
3. Where should `state.json` growth stop? The health record is bounded, but is a separate
   `health.json` preferable so `putState` callers (`internal/store/store.go`, `snapshot.go`) cannot
   clobber it?
4. Default `silence_factor` and sample count, and whether silence should ever escalate beyond a flag.
5. Should `robots.status = disallowed` auto-pause the module rather than retry each pass?
6. Is the manifest `terms` key acceptable in an open repository, or should it be a free-text `notes`
   key so TIDED does not imply it checks anything?
