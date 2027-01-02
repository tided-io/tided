# Calendar-Aware Freshness and Ordered Source Fallback

> Status: the calendar and the tiers are built, in the form of
> [DR-007](../decisions/DR-007-freshness-model-and-policy-gates.md); the chain of sources is not.
> Proposed by `@kitsumiko` in #8 on 2026-12-19; the sections below are the proposal as it was written,
> and their "today" is that day.
>
> - **Built:** days, hours, closed dates and time zone of a source, `fresh_for`, `hold_for`, ages
>   counted in open hours, and the tiers `fresh`, `stale_held` and `missing`, as `freshness_tier` in
>   reads and in `tided features` (`internal/freshness`).
>   [Kept Sources](../user/kept-sources.md#a-source-that-publishes-at-set-times) explains it to a user.
> - **Built differently:** the table is `[module.freshness]`, `hours` is a list, the dates are in
>   `closed`, and there are two presets. A closed source is not asked at all unless
>   `background_refresh` is set. A failed check makes the tier `missing` unless
>   `hold_on_transient_error` is set (open question 2). `hold_for` is `fresh_for` unless it is set
>   (open question 4).
> - **Not built:** § 3.3. A module has one source, and `allow_fallback_mirror` is accepted and does
>   nothing. Also `closed_file`, `fresh_until`, `hold_until` and `active_age` in the envelope, and the
>   tier in `tided_list` and `tided status`.
>
> Extends `store.Stale` and the freshness fields of DESIGN.md §6.2. Depends on
> [fetch-outcomes-source-health.md](fetch-outcomes-source-health.md) (outcome classes) and
> [time-fields.md](time-fields.md) (`source_as_of`). Related: [discovery.md](discovery.md). Follows
> [DR-001](../decisions/DR-001-independent-and-clean-room.md) and
> [DR-003](../decisions/DR-003-open-source-scope-and-contracts.md).

## 1. Problem

### 1.1 Staleness ignores when a source can publish

`store.Stale(m, s)` (`internal/store/store.go`) is true when any error is recorded, when `LastSuccess`
is zero, or when `time.Since(s.LastSuccess) > schedule`. It measures wall-clock age against the polling
period, which is a fact about TIDED, not about the source.

Consequences for consumers:

- A source that publishes only on business days looks stale for a whole weekend relative to a
  `schedule = "12h"` module, or the operator loosens the schedule to avoid noise and loses precision on
  weekdays.
- A source whose publishing day is observed on a regional holiday is "stale" on a day nothing should
  have appeared.
- A consumer deciding whether yesterday's value is still good cannot say "good until the source's next
  publishing opportunity plus an hour".
- There is a single bit. A value held from the last good fetch while the source is down is reported
  with the same `stale: true` as a module that never fetched.

Use cases: a research agent consuming a daily publication that appears only on working days; an agent
watching many small municipal notice pages that update during office hours; back-testing over published
data where "was this value current at time T" must be answerable without counting weekends against it.

### 1.2 One source, no alternate

A module is one `source`. If it fails, the module is stale until it recovers. Many facts are published
in more than one place (an agency page and its mirror, a primary feed and a secondary aggregator, a
current-year URL and an archive URL). Today the operator can define two modules, but then consumers must
know to read both and reconcile; the dedupe key in DESIGN.md §6.1 (`source` plus `shape`) treats them
as unrelated.

## 2. Goals and non-goals

Goals:

- Express a staleness budget in source-active time, so closed periods do not consume it.
- Replace the single `stale` bit with explicit tiers: `fresh`, `stale-held` and `missing`, while
  keeping `stale` as a derived boolean.
- Let a module declare an ordered chain of sources, and record which source served each stored slice.

Non-goals:

- No bundled holiday data and no network lookups of calendars. Calendars are declared in the manifest
  or in a referenced file. The standard library (`time`, optionally `time/tzdata`) supplies time zones
  and keeps `CGO_ENABLED=0`.
- No merging or voting across sources. One slice comes from one source; TIDED does not blend values.
- No change to polling. `schedule` still drives how often TIDED tries; this document changes how age is
  judged and which URL is tried.
- No promise that a fallback source is as authoritative. Provenance is reported, not ranked.

## 3. Proposed shape

### 3.1 Active calendar

A manifest `[module.active]` table describes when the source can publish. Everything is optional;
absent means "always active", which reproduces today's behaviour.

```toml
[[module]]
name = "daily-bulletin"
source = "https://example.org/bulletin/latest"
schedule = "2h"
fresh_for = "4h"            # budget in source-active time
hold_for = "3d"             # how long a held value is still served as stale-held

[module.active]
timezone = "Europe/Berlin"
days = ["mon", "tue", "wed", "thu", "fri"]
hours = "07:00-19:00"       # optional; default whole day
closed_dates = ["2026-12-25", "2026-12-26"]   # explicit dates
closed_file = "calendars/de-holidays.txt"      # optional; one ISO date per line, relative to the manifest
```

`active_elapsed(from, to)` is the length of overlap between `[from, to]` and the active windows. It is a
pure function of the manifest and two instants, using `time.LoadLocation` for the zone. Daylight-saving
transitions are handled by constructing windows per local calendar day, not by adding 24-hour steps.

### 3.2 Tiers

Evaluate `age = active_elapsed(last_verified, now)`, where `last_verified` is the health-record
`last_verified` from [fetch-outcomes-source-health.md](fetch-outcomes-source-health.md) (today's
`LastSuccess`):

| Tier | Condition | `stale` |
|---|---|---|
| `fresh` | there is a stored version and `age <= fresh_for` | false |
| `stale_held` | stored version exists, `fresh_for < age <= hold_for` | true |
| `missing` | no stored version, or `age > hold_for` | true |

`fresh_for` defaults to `schedule` (as today, in wall-clock terms when no calendar is configured), and
`hold_for` defaults to unbounded, which reduces to the current two-state behaviour: `fresh` or
`stale_held`. Errors do not by themselves leave `fresh`: a transient failure within budget is
`fresh` with `health.state = degraded`, so one flaky poll does not flip consumers, while `last_outcome`
still says what happened (and a failure can never read as "unchanged", per the outcomes proposal). This
is a deliberate change of meaning relative to `Stale` returning true on any error, taken so the tier
reflects the age of the information, and called out in open question 2.

Envelope additions (`internal/envelope/envelope.go`, `omitempty`): `freshness_tier`,
`fresh_until` (the wall-clock instant the current value leaves `fresh`, computed by walking active
windows forward, so a Friday-evening fetch reports Monday), `active_age` (duration), and
`hold_until`. `tided_list` and `tided status` print the tier next to `stale`.

### 3.3 Source chain

```toml
[[module]]
name = "daily-bulletin"
sources = [
  "https://example.org/bulletin/latest",
  "https://mirror.example.net/bulletin/latest",
  "https://example.org/archive/bulletin-current.html",
]
shape = "page"
```

`source` stays valid as shorthand for a one-element chain; `source` and `sources` together are an
error. On each poll the keeper tries sources in order and stops at the first that yields `changed` or
`unchanged`. It falls through to the next only on `failed_retryable` after the local retry policy is
exhausted or `failed_permanent` (and `failed_config` for that source), as defined in the outcomes
proposal. `unchanged` from source 1 never triggers fallback, because that would mask the primary being
healthy with a mirror that lags.

Each stored version records provenance in `index.json` (additive):

```json
{
  "paths": { "index": { "sha256": "...", "bytes": 4120, "mimeType": "text/html" } },
  "served_by": { "index": 1, "source": "https://mirror.example.net/bulletin/latest" }
}
```

and the envelope gains `served_by` (zero-based chain index), `served_by_source` and `primary_stale_since`
when a fallback served the slice. For multi-path modules (`pages`) a slice is a path, and different
paths of one version may differ by source only if the shape supports it; the first slice keeps one source
per version (open question 5).

Primary recovery: every poll starts at the head of the chain, so the primary is retried each time; there
is no sticky failover. When the primary succeeds again, the next version records `served_by: 0`. A
content-hash change caused only by switching sources is recorded as a version with a `source_switch`
marker in `index.json`, so a consumer reading history does not mistake a mirror's formatting for a
change in the facts (cf. [version-history-and-removals.md](version-history-and-removals.md)).

The dedupe key becomes the full ordered source list plus `shape`; two modules sharing only the first
URL are fetched separately unless their chains are equal (open question 6).

Conditional validators (`State.ETag`, `State.LastModified`) are stored per source index, since an ETag
from one origin is meaningless to another, and sent only to the source that issued them (the existing
`hop == 0` rule in `fetchInternal`).

## 4. Compatibility and migration

- A module with no `[module.active]`, `fresh_for`, `hold_for` or `sources` computes `fresh` exactly when
  `Stale` is false today, except for the error rule (open question 2). All manifest keys are optional
  and additive; `source` keeps working. Unknown keys are not rejected outside news
  (`internal/manifest/manifest.go`), so validation of the new keys is part of the work.
- `stale` remains in the envelope, `tided_list`, `tided status -json` and the policy features
  (`internal/policy/features.go`, which already exports a `stale` feature); it is derived as
  `tier != fresh`. The exported feature set is a downstream contract (DR-006) and gets new features
  rather than changed ones.
- `state.json` and `index.json` additions are `omitempty`; existing versions lack `served_by`, which
  reads as "single source".
- The workers need no change for tiers. A chain is a keeper-side loop over existing `WorkerRequest`
  calls.
- DESIGN.md §6.1's statement "a shared source is fetched once on the shortest schedule any project asks
  for" needs a clause for chains.

## 5. Test plan

- `active_elapsed` table tests with a fake clock: overnight windows, weekends, a closed date, a window
  crossing midnight, time zones east and west of UTC, both DST transitions, `hours` omitted, empty
  calendar equals wall clock.
- `fresh_until` walks forward over a weekend and a closed date to the right instant.
- Tier tests: boundaries at exactly `fresh_for` and `hold_for`; never fetched is `missing`; held value
  after failures is `stale_held`; a failed poll inside budget stays `fresh` with `degraded` health.
- Chain tests with `httptest` servers: primary 503 then mirror serves (`served_by = 1`); primary
  `unchanged` never touches the mirror; primary recovery on the next poll; both down yields the stored
  version in `stale_held`; permanent failure on the primary skips straight to the mirror; per-source
  validators are not cross-sent.
- Envelope and `tided_list` golden outputs for each tier and for `served_by`.
- Back-compat test: the existing store, envelope and status tests pass unchanged for a module without
  new keys.
- An acceptance script alongside `hack/acceptance/m1.sh`; registered in `phases.json` on
  implementation.

## 6. Alternatives considered

- **Tune `schedule` per module around weekends.** Cannot express closed days or budgets in
  active time, and still yields one bit.
- **Cron-style schedules instead of durations.** Controls when TIDED polls, not how age is judged, and
  adds a cron parser; the proposal keeps `schedule` unchanged.
- **Bundle regional holiday tables.** Needs ongoing curation and region choices that are not the
  project's to make; a declared file keeps data with the operator.
- **Model fallback as separate modules plus a view.** Pushes reconciliation to every consumer, loses the
  per-slice provenance and duplicates storage.
- **Merge or vote across sources.** Violates the "exact, never ranked" stance (R-12) and makes
  provenance unclear.
- **Sticky failover to the mirror.** Hides primary recovery and lets a lagging mirror persist.

## 7. Open questions for the maintainer

1. Is lower priority correct, or should the tier names and `freshness_tier` field be reserved now so the
   other proposals do not collide with them?
2. Should a transient failure inside `fresh_for` keep the tier `fresh` (proposed), or should any
   recorded error keep today's `stale = true`?
3. Is a declared `closed_file` acceptable, or should calendar data be a driver or lens concern?
4. Which defaults: `hold_for` unbounded, or bounded (for example 10 times `schedule`)?
5. May different paths of a multi-path version come from different chain members, or must a version
   come from one source?
6. How should the dedupe key and "fetch once" sharing interact with chains whose heads differ?
7. Should fallback require an explicit per-module opt-in acknowledging a mirror is non-authoritative, to
   keep the evidence story in DR-001 and DR-003 clean?
