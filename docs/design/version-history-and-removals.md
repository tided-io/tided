# Version History Access and Item Removal Records

> Status: built, without the reasons for a removal. Proposed by `@kitsumiko` in #8 on 2026-12-19; the
> sections below are the proposal as it was written, and their "today" is that day.
>
> - **Built:** `tided versions`, `tided diff`, `tided removals`, `tided read -version` and `-as-of`,
>   with the same in `tided_versions`, `tided_diff`, `tided_removals` and `tided_read`
>   (`internal/store/history.go`, `diff.go`, `removals.go`). Diffs are framed, and charged like reads.
>   `keep_versions` sets how far back versions and diffs reach; of the removals the newest 2,000 are
>   kept.
>   [Kept Sources](../user/kept-sources.md#what-changed-what-went-what-it-said-before) explains it to
>   a user.
> - **Built differently:** a version is asked for by its number, which stays the same when older ones
>   are pruned. The keeper finds removals by comparing two stored versions, at the first check that
>   misses an item, and notes what went (`path`, `link`, `feed_item`, `json_key`, `csv_row`), in which
>   version and when it noticed.
> - **Not built:** reasons with their evidence, `confirm_passes`, `last_seen_at`, `reappeared`, and
>   the safety rule of § 3.4: a page of a site that fails once is missing from that version and noted
>   as removed. Also `version` and `as_of` for `tided_grep`, `removals=` in `tided_list`, `version` and
>   `historical` in the envelope, and a backfill.
>
> Extends DESIGN.md §6.2 (MCP contract) and §6.5 (store). Depends on
> [time-fields.md](time-fields.md) (`knowable_at`) for as-of reads and on
> [untrusted-content-envelope.md](untrusted-content-envelope.md) for framing diff output. Related:
> [discovery.md](discovery.md) (module-level relocation after `404`/`410`),
> [page-components.md](page-components.md). Follows
> [DR-001](../decisions/DR-001-independent-and-clean-room.md) and
> [DR-003](../decisions/DR-003-open-source-scope-and-contracts.md).

## 1. Problem

### 1.1 History is stored but unreadable

`store.PutFilesWithValidators` writes a new `versions/<timestamp>/` directory whenever a path or
digest changes (DESIGN.md §6.5). Every read path goes through `latestIndex` / `loadIndex`
(`internal/store/store.go`), which sorts directory names and takes the last one. `store.Latest`,
`store.LatestPath`, `store.Paths` and `store.LatestMeta` therefore only ever see the newest version.
`tided_read` and `tided_grep` (`internal/mcpserver/server.go`) and `tided read` / `tided grep`
(`cmd/tided/main.go`) expose no version selector. `tided_list` prints only a version count
(`versions=%d`). The history exists to support "what did this say before", and no surface answers it.

Two further observations from the code:

- DESIGN.md §6.5 states per-module retention (`keep_versions`, default 50, pruned on each successful
  fetch). The only pruning I found is `store.PruneNews` (`internal/store/snapshot.go`); I did not find
  a generic `keep_versions` implementation. Whether retention exists affects how deep history can be,
  so it is an open question below, not an assumption.
- A 304 or identical body adds no version and moves no `changed_since`; history therefore contains
  only real changes, which suits diffing.

### 1.2 Item disappearance is invisible

For single-document shapes, a change is a change. For listing shapes, the interesting event is often
that one item went away while the rest stayed:

- `shape = "pages"` (`CrawlPages`, `internal/fetch/pages.go`) stores one path per page. When a page
  stops being linked or starts returning an error, the new version simply has fewer paths.
  `PutFilesWithValidators` notices a different path count, so it stores a version, but records neither
  which path left nor why.
- `shape = "links"` (`fetch.Links`, `internal/fetch/links.go`) is a sorted list of
  `<url>\t<text>` lines. A removed line is only visible by diffing two stored versions.
- `shape = "feed"` (`fetch.Feed`) renders entries as numbered text blocks; an entry that drops out of a
  rolling window and an entry the publisher deleted look the same.

Use cases: a research agent consuming a publisher's report index that must know a report was withdrawn,
not merely that the index changed; an agent watching many small municipal notice pages, where a notice
taken down is a different fact from a notice that aged off a ten-item list; back-testing over published
data, where an item that existed and was later removed must stay represented as having existed.

Page-level `404`/`410` today is a module-level failure routed to relocation (discovery `-mode
relocate`). That is the right response when the whole source moved. It is the wrong frame when the
source is a listing and one item disappeared.

## 2. Goals and non-goals

Goals:

- Read any stored version by id, and by as-of time using `knowable_at`, over MCP and CLI.
- Diff two versions of a module or path, bounded by the existing read budget.
- Detect item-level removal for `pages`, `links` and `feed`, and emit a dated, reasoned record.
- Keep removal records durable and queryable, and never confuse them with module relocation.

Non-goals:

- No semantic diffing or summarising; the diff is textual and exact (R-12).
- No deletion of data: removal records never delete stored versions.
- No inference of when an item was actually removed; TIDED records bounds (`last_seen`, `detected`).
- No change to what constitutes a changed version (R-21).
- No new retention policy beyond asking the question in section 7.

## 3. Proposed shape

### 3.1 Store API

Additive functions in `internal/store`, keeping `Latest*` unchanged:

```go
type VersionInfo struct {
    ID         string // directory name, e.g. 2026-11-07T22-00-04.118203000Z
    ObservedAt time.Time // knowable_at, see time-fields.md
    Paths      map[string]PathInfo // sha256, bytes, mime
}
func Versions(project, name string) ([]VersionInfo, error)           // oldest first
func VersionAt(project, name string, asOf time.Time) (VersionInfo, error) // newest with ObservedAt <= asOf
func PathAtVersion(project, name, version, path string) ([]byte, string, error)
```

Version ids are the existing directory names; they sort chronologically already (`loadIndex` relies on
`sort.Strings`). A `version` argument accepts the id, or the alias `latest`, or `~N` for N versions back.

### 3.2 MCP tools

- `tided_versions {module, limit?}`: list versions newest first as lines
  `<id>\tknowable_at=...\tpaths=N\tbytes=B\tsha256=<first path digest>`. Metadata only, so no budget
  charge beyond the output size and nothing needs framing.
- `tided_read` gains `version` and `as_of` (RFC 3339). They are mutually exclusive. The envelope gains
  `version` and `latest_version` so a reader knows it is looking at history, and `historical: true`
  when the version is not the newest. `fresh_as_of` and `stale` still describe the module, not the
  version; `knowable_at` describes the version.
- `tided_grep` gains the same `version` and `as_of`.
- `tided_diff {module, path?, from, to?, context?, max_bytes?}`: unified text diff from `from` to `to`
  (default latest). Output is a trusted header (`from`, `to`, `knowable_at` for both, bytes added and
  removed, `truncated`) followed by the diff, framed per
  [untrusted-content-envelope.md](untrusted-content-envelope.md) because diff hunks carry source text.
  It goes through `budget.Decide` and `budget.Charge` like `tided_read`. Binary paths report a digest
  change and no hunks (`envelope.IsBinary`).

CLI mirrors: `tided versions <module>`, `tided read <module> -version V | -as-of T`,
`tided diff <module> [-path P] -from V [-to V]`. The diff is a small standard-library line diff
(Myers) in a new `internal/textdiff` package; no dependency and no cgo (R-26). Diffs of the `pages` and
`folder` joins operate per path, with added and removed paths listed first.

### 3.3 Item identity

An item has a kind and a stable identity key:

| Shape | Item | Identity |
|---|---|---|
| `pages` | one stored page path | normalized store path (`storePathForURL`) |
| `links` | one `<url>` line | resolved URL (the first column of `fetch.Links`) |
| `feed` | one entry | feed `id` or `guid`; else `link`; else a hash of title and date |
| `folder` | one file | relative path |

The worker already knows items when it shapes them. Rather than have the keeper re-parse stored text,
`WorkerResponse` (`internal/fetch/worker.go`) gains an optional `items` array
`[{id, kind, title?, url?, published?}]` for the shapes above, additive in the style of the existing
optional keys. Where an external driver omits it, the keeper derives items from the stored version
only for `pages` and `folder` (the path list) and reports `items_unavailable` for the rest.

### 3.4 Removal detection and reasons

On storing a new version, the keeper compares the item set to the previous version. Each item present
before and absent now yields a candidate removal, assigned a reason by evidence, strongest first:

| Reason | Evidence | Applies to |
|---|---|---|
| `gone_confirmed` | the item URL was fetched in this pass and returned 404 or 410 | pages, links with `verify = true` |
| `unlinked` | item's page still fetches (200) but nothing links to it from the crawl set | pages |
| `delisted` | the listing no longer contains the item, listing size roughly stable | links, feed |
| `window_rollover` | listing is at its observed maximum size and the removed item was the oldest by published date or position | feed, links |
| `listing_unavailable` | not a removal: the listing itself failed or shrank by more than a threshold in one pass, so no removals are asserted | all |

The last row is the safety rule: a partially failed crawl or a truncated feed must not generate
removals. This ties directly to [fetch-outcomes-source-health.md](fetch-outcomes-source-health.md):
only `changed` or `unchanged` outcomes can produce removal candidates, and a pass that fetched fewer than
a configurable fraction of last pass's pages produces none.

Removal is not asserted on first sight: a candidate must be absent in `confirm_passes` consecutive
successful passes (default 2) before it is recorded, to absorb transient listing glitches.

### 3.5 Removal record

Append-only `removals.jsonl` per module, written in the same state transaction as the version:

```json
{
  "schema": "tided.removal/v1",
  "item": "https://example.org/notices/2026-014",
  "kind": "page",
  "reason": "gone_confirmed",
  "last_seen_version": "2026-11-01T09-00-02.000000000Z",
  "last_seen_at": "2026-11-01T09:00:02Z",
  "detected_at": "2026-11-08T09:00:05Z",
  "evidence": { "http_status": 410, "confirm_passes": 2 }
}
```

`detected_at` is the keeper's observation, not a claim about when the publisher acted; `last_seen_at`
and `detected_at` bracket the removal. Re-appearance appends a `reappeared` record (`kind` unchanged,
`reason = "reappeared"`) and never edits earlier lines. The removed item's content stays in the older
versions and remains readable through 3.2, so "this existed" is preserved.

Surfacing: `tided_list` appends `removals=N` (count in the last 30 days) and the envelope gains
`recent_removals` (count) pointing at a new `tided_removals {module, since?, limit?}` tool and
`tided removals <module>` command. Removals feed the `silent` and health logic only as information.

### 3.6 Difference from relocation

`404`/`410` on the module's own `source` stays a `failed_permanent` outcome and a pointer to discovery
relocation. Item-level `gone_confirmed` is only recorded when the listing itself is healthy. The two
never share a record type.

## 4. Compatibility and migration

- New tools and parameters are additive; existing `tided_read` and `tided_grep` calls behave as
  today. Envelope additions (`version`, `latest_version`, `historical`, `recent_removals`) are
  `omitempty`.
- No on-disk migration for versions. `removals.jsonl` is created on first removal. Past removals are
  not reconstructed, because older versions lack item identity for feeds; for `pages` and `folder`, an
  optional `tided removals --backfill` could replay path sets from stored versions (open question 4).
- The wire contract gains only optional `items`; workers that omit it keep working.
- Version ids are public once exposed. The directory-name format
  (`2006-01-02T15-04-05.000000000Z`) becomes a contract; the proposal treats it as opaque to clients.
- Budget: `tided_versions` and `tided_removals` are small and metadata-only; diffs are charged like
  reads.

## 5. Test plan

- `internal/store/store_test.go`: write N versions with controlled clocks; `Versions` order; `VersionAt`
  boundary (equal, just before, before first); `PathAtVersion` for a path absent from a version.
- `internal/textdiff`: golden unified diffs (insert, delete, move, empty, no trailing newline, CRLF,
  large input bounded by `max_bytes`).
- `internal/mcpserver/server_test.go`: `tided_versions`, `tided_read -version/-as_of`, `tided_diff`,
  error for unknown version, budget refusal for a diff over the ceiling, framed diff output.
- Removal fixtures with `httptest`: pages crawl where one page starts returning 410; a page that
  becomes unlinked; a feed window of ten items rolling; a feed that returns an empty body once (no
  removals asserted); a links listing that loses a row for one pass and regains it (not recorded with
  `confirm_passes = 2`); partial crawl with timeouts (none asserted).
- Idempotence: re-running the same pass appends no duplicate record.
- An acceptance script in the style of `hack/acceptance/discovery.sh`; registered in
  `hack/acceptance/phases.json` upon implementation.

## 6. Alternatives considered

- **Only a `tided diff` CLI.** Leaves MCP-only harnesses without history, which is the audience for
  `tided_list` and `tided_grep` in the first place.
- **Put removals in the version index (`index.json`).** Couples a fact about the source to a version,
  and removals are not versions (no content changes at a removal event for some shapes).
- **Infer removal from path-count change.** Already visible as a changed version, but carries no item,
  reason or date.
- **Treat every `404` as removal.** Conflates whole-source relocation with item removal and invites
  false removals during outages.
- **Use an external diff library.** Not needed; a small Myers diff keeps `CGO_ENABLED=0` trivial.

## 7. Open questions for the maintainer

1. Is generic `keep_versions` retention (DESIGN.md §6.5) implemented somewhere I missed, and should
   history access wait for it, so version ids do not become promises about depth?
2. Should `as_of` be in the first slice, or only `version`? `as_of` depends on
   [time-fields.md](time-fields.md) being accepted.
3. Where should item extraction live: worker (`items` in the wire contract, as proposed) or keeper
   re-parsing stored text? The former touches the driver contract.
4. Backfill of removals from existing versions: offer it, or start fresh to keep records honest?
5. Default `confirm_passes` and the crawl-shrinkage threshold for `listing_unavailable`.
6. Should `tided_diff` operate across module joins (`## <path>` convention) or per path only?
7. Is `removals.jsonl` per module the right home, or should removals be a path in the version index so
   a single read gets content and history?
