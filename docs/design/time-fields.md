# Separate Time Fields (`fresh_as_of`, `source_as_of`, `knowable_at`)

> Status: built for sources of one page, file or feed. Proposed by `@kitsumiko` in #8 on 2026-12-19;
> the sections below are the proposal as it was written, and their "today" is that day.
>
> - **Built:** `source_as_of` with `source_as_of_basis`, read by the fetch worker or by an external
>   reader, kept with the module and with each version, and shown by `tided read`,
>   `tided status -json`, `tided versions -json`, `tided_list`, `tided_read`, `tided_grep`,
>   `tided_versions` and `tided_fetch` (`internal/webdate`, `internal/fetch`, `internal/store`).
>   [Kept Sources](../user/kept-sources.md#three-times) explains it to a user.
> - **Built differently:** without a date both fields are left out, and there is no basis `none`. Any
>   date an external reader finds in a file has the basis `reader-meta`. A date from before 1990, or
>   less than ten seconds older than the answer, counts as none. The worker reads the date and the
>   keeper checks it again. The time a version was captured stays in the name of its directory and is
>   shown as `captured_at`; no `observed_at` is written.
> - **Not built:** `sitemap-lastmod`, a date for a module of several pages, a date for a page read in
>   a browser, the name `knowable_at`, and `annotations.lastModified`, which no resource carries.
>
> Extends the read contract of [DESIGN.md](../DESIGN.md) §6.2 and the store layout of §6.5.
> Pairs with [fetch-outcomes-source-health.md](fetch-outcomes-source-health.md) and
> [version-history-and-removals.md](version-history-and-removals.md). Follows
> [DR-001](../decisions/DR-001-independent-and-clean-room.md) and
> [DR-003](../decisions/DR-003-open-source-scope-and-contracts.md) (open contracts stay additive).

## 1. Problem

TIDED reports one time with every read: `fresh_as_of`, "the UTC time of the last successful fetch
that produced the content a read returns" (DESIGN.md §0). In code it is `store.State.FreshAsOf`
(`internal/store/store.go`), set to `now` by both `PutFilesWithValidators` and `TouchNotModified`,
and surfaced as `Envelope.FreshAsOf` in `internal/envelope/envelope.go`. A second field,
`changed_since`, records when stored content last differed from the version before it.

Those two fields answer "when did the keeper last look" and "when did the keeper last see a
difference". They do not answer three questions real consumers ask:

1. **How old is the information itself?** A research agent consuming published reports needs to know
   that a page checked a minute ago still carries a report dated three weeks earlier. A page with
   `fresh_as_of` of one minute ago and a source-declared date of last month is fresh to the keeper and
   old to the world. A staleness decision made from `fresh_as_of` alone either over-trusts the content
   (it was checked recently) or, if the consumer uses `changed_since` as a proxy, confuses "the page
   chrome changed" with "new information was published".
2. **When could a consumer have known this?** Back-testing over published data, or any audit of what
   an agent knew when it acted, needs a version-level "this exact content was first visible to us at T"
   that is never earlier than the keeper's first observation. A source-declared date is the wrong
   field here because publishers backdate, and a first fetch of an old page is not knowledge from the
   page's publication date. Using `source_as_of` as the visibility time leaks the future into the past
   (look-ahead). Using `fresh_as_of` is wrong in the other direction because it moves on every poll.
3. **Which time is which?** Today `State.LastModified` stores the HTTP `Last-Modified` header
   verbatim, but only as an opaque conditional-GET validator for `If-Modified-Since`; it is never
   parsed, never shown in the envelope and is cleared when a version is stored without one. Feed item
   dates (`pubDate`, Atom `updated`, RDF `date`) are printed as text by `fetch.Feed`
   (`internal/fetch/feed.go`) and never parsed. Sitemap `lastmod` is read nowhere in `internal/`.

## 2. Goals and non-goals

Goals:

- Keep `fresh_as_of` and `changed_since` exactly as they are.
- Add `source_as_of`: the best source-declared as-of time for the content served, with the basis
  that produced it, so a consumer can judge age without trusting a bare timestamp.
- Add `knowable_at`: the earliest time the keeper observed this exact version, per version.
- Make the three times independently absent. Unknown is omitted, never fabricated, and never copied
  from another field.
- Make staleness policies and look-ahead-safe reads possible for consumers, and for the as-of read
  proposed in [version-history-and-removals.md](version-history-and-removals.md).

Non-goals:

- No change to how `stale` is computed (`store.Stale`). Staleness budgets in source-active time are
  [calendar-freshness-source-fallback.md](calendar-freshness-source-fallback.md).
- No ranking, no "freshest source wins" logic, and no claim that a declared date is true. TIDED
  reports what the source declared and which header or element said so.
- No wall-clock trust beyond the keeper's own clock. `knowable_at` is the daemon's clock reading at
  store time.
- No retroactive reconstruction of when content was published.

## 3. Proposed shape

### 3.1 The three times

| Field | Meaning | Source | Moves when |
|---|---|---|---|
| `fresh_as_of` (exists) | last successful verification by the keeper | `State.FreshAsOf` | every successful poll, including 304 |
| `source_as_of` (new) | the as-of time the source declares for the content | see 3.2 | the declared value changes |
| `knowable_at` (new) | first time the keeper observed this exact version | version directory write time | never, once the version is stored |

`changed_since` is unchanged and remains a keeper observation, not a publication time.

### 3.2 Source-declared time and its basis

`source_as_of` is accompanied by `source_as_of_basis`, one of:

- `last-modified`: the HTTP `Last-Modified` response header (RFC 9110 section 8.8.2), parsed with
  `http.ParseTime`. Only trusted for `page`, `raw` and `json` shapes, and only when the value is not
  after the keeper's `now`.
- `feed-updated`: the feed-level `updated` (Atom, RFC 4287) or `lastBuildDate` (RSS 2.0).
- `item-max`: the newest parsed item date among the entries `fetch.Feed` rendered. This is the
  usual meaningful value for a feed, because feed-level dates are often just "generated now".
- `sitemap-lastmod`: the `<lastmod>` of the URL in a sitemap, when discovery
  (`internal/discover`) supplied one for a `links` or `pages` module.
- `none`: nothing declared. In this case `source_as_of` is omitted.

Parsing failures, future dates and obviously constant values (a date equal to `fresh_as_of` on every
poll to the second) yield `basis = "none"` rather than a guess. The worker returns the candidate in
`WorkerResponse` as an optional `source_as_of` string plus basis (additive, `omitempty`, in the style
of the existing `etag` and `last_modified` fields in `internal/fetch/worker.go`); the keeper validates
and stores it. An external driver may supply it too, which keeps format knowledge out of the keeper.

### 3.3 Per-version time

Each version directory is created in `PutFilesWithValidators` with a name derived from `now`
(`2006-01-02T15-04-05.000000000Z`). That name is already the first-observation time of a version,
because versions are only written when content changes. The proposal makes it explicit and durable
rather than implicit in a directory name:

```json
// versions/<id>/index.json (additive)
{
  "paths": { "index": { "sha256": "...", "bytes": 4120, "mimeType": "text/plain" } },
  "observed_at": "2026-11-08T14:00:12Z",
  "source_as_of": "2026-11-07T09:30:00Z",
  "source_as_of_basis": "item-max"
}
```

`observed_at` is the value exposed as `knowable_at`. `source_as_of` is written only at version
creation; the `state.json` copy (`State.SourceAsOf`, `State.SourceAsOfBasis`) tracks the latest poll
so an unchanged-but-verified poll can still report that the source re-declared itself.

### 3.4 Envelope and tool changes

New optional `Envelope` fields in `internal/envelope/envelope.go`, all `omitempty`:

```json
{
  "fresh_as_of": "2026-11-08T14:00:12Z",
  "changed_since": "2026-11-07T22:00:04Z",
  "source_as_of": "2026-11-07T09:30:00Z",
  "source_as_of_basis": "item-max",
  "knowable_at": "2026-11-07T22:00:04Z",
  "version": "2026-11-07T22-00-04.118203000Z"
}
```

- `tided_list` (`internal/mcpserver/server.go`) adds `source_as_of=` and `knowable_at=` columns after
  `changed_since`, using the same `-` placeholder as `fmtStamp`.
- `tided_grep` first line today is `fresh_as_of=... stale=...`; it appends `source_as_of=...` when known.
- `tided status -json` (`cmd/tided/status.go`, `StatusEntry`) adds `source_as_of`, `source_as_of_basis`
  and `knowable_at`.
- MCP resource `annotations.lastModified` keeps its current meaning (`fresh_as_of`). DESIGN.md §6.2
  says that is the annotation's value; it is not changed here. See open question 3.

### 3.5 How consumers use them

- Staleness: "the world is quiet" is `now - source_as_of` large while `fresh_as_of` is recent. That is
  different from a source TIDED cannot reach, which is `fresh_as_of` old (see the outcomes proposal).
- Look-ahead safety: a consumer replaying as of time T may use only versions with `knowable_at <= T`,
  regardless of `source_as_of`. A version with `source_as_of < T < knowable_at` was not knowable at T.
- Audit: an agent output records `sha256`, `version` and `knowable_at` and can be checked later.

## 4. Compatibility and migration

- Envelope and `state.json` changes are additive and `omitempty`. A v1 consumer that ignores unknown
  keys is unaffected. `tided_list` and `tided_grep` are line formats read by models, not parsers;
  appended `key=value` pairs keep the current prefix order.
- Existing versions have no `observed_at`. A reader derives `knowable_at` from the version directory
  name, which is the same instant; no rewrite is required and no migration command is needed. Versions
  whose directory name does not parse are served without `knowable_at`.
- Existing `state.json` files lack the new fields and decode to zero values, which render as absent.
- `source_as_of` is unknown for all existing versions and stays unknown. TIDED does not backfill it
  from stored content.
- The wire contract in [pluggable-drivers.md](pluggable-drivers.md) gains optional response keys only;
  drivers that do not emit them continue to work.

## 5. Test plan

- `internal/envelope/envelope_test.go`: golden JSON with and without the new fields; omitted when
  zero; basis present exactly when time present.
- `internal/store/store_test.go`: `observed_at` equals directory time; a second identical fetch does
  not change `knowable_at` but moves `fresh_as_of`; 304 (`TouchNotModified`) leaves versions untouched;
  legacy index without `observed_at` yields the directory-derived value.
- `internal/fetch` fixtures served by `httptest`: a page with `Last-Modified`; RSS, Atom and RDF feeds
  with several item dates (`item-max` picks the newest); malformed dates; future dates rejected;
  a constant "now" date classified `none`; a sitemap fixture with `lastmod`.
- An acceptance script in the style of `hack/acceptance/m2.sh` that serves a page whose declared date
  stays old while polls continue, then asserts `fresh_as_of` advances and `source_as_of` does not.
- A look-ahead fixture: version A (`knowable_at` t1), version B backdated (`source_as_of` earlier
  than t1, `knowable_at` t2). Assert B's `source_as_of < t1` while `knowable_at = t2 > t1`.
- When implemented, the gate is registered in `hack/acceptance/phases.json` per CONTRIBUTING.md.

## 6. Alternatives considered

- **Reuse `changed_since` as the source time.** It records when the keeper saw a difference, which is
  not when the source published, and is unset for the first version by design.
- **Expose raw `Last-Modified` only.** Cheap, but it is absent on many sources, wrong on some (static
  hosts report deploy time), and meaningless for feeds and sitemaps. The basis field is the point.
- **A single `as_of` field that picks the best of the three.** Hides which clock is speaking and
  makes the look-ahead case impossible, because the best clock for age is the worst one for visibility.
- **Make `knowable_at` an explicit stored state field only.** A per-version field (3.3) survives
  pruning and moves with the version if versions are ever exported; a `state.json` field would not.
- **Parse dates from page bodies with heuristics.** Rejected: it is a lens-level concern and brittle;
  an external driver may do it and return the value.

## 7. Open questions for the maintainer

1. Is `knowable_at` the right public name, or `first_seen_at`? The former states intent; the latter
   states mechanism and is less likely to be over-read as a guarantee.
2. Should `source_as_of` for multi-path modules (`pages`, `folder`) be the max of path times, a
   per-path value in `index.json`, or omitted? A per-path value is truthful but widens the index.
3. Should the MCP `annotations.lastModified` stay `fresh_as_of`, or move to `source_as_of` when known?
   The spec meaning of `lastModified` leans to the content time, but changing it alters a documented
   behaviour.
4. How strict should basis validation be (reject dates before 1990, or after `now` plus a skew)?
5. Should the worker or the keeper own date parsing? Worker-side keeps format code isolated (R-17);
   keeper-side keeps one implementation for external drivers.
6. Does `knowable_at` need a clock-integrity note (daemon down for a week, then catches up), or is
   "keeper observation time" sufficient documentation?
