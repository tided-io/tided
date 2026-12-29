# Local reference upkeep bridge

Status: implemented and fixture-verified 2026-11-14 (`hack/acceptance/upkeep.sh`). Provides a
bounded acquisition and status interface for explicitly bound local reference notes. The keeper
runs it itself and gives only the network reads to a child process. It implements no MCP writes.

## Contract

An explicitly selected project has a `.oakfall/tided/connection.json` below its project root.
`projectRoot` resolves relative to that manifest. Source-note and artifact paths are relative
to that root. The keeper writes only its own bridge status, immutable captures and run records;
Oakfall owns Markdown changes and `applied.json`. Personal notes are never an acquisition input.

Connection schema `tided.upkeep/v1` contains `connectionId`, `name`, `projectRoot`,
`intervalSeconds`, optional `timezone`, `paused` and `sources`. Each source declares `id`, `notePath`, `url` and
`adapter: church-article`. The first adapter accepts official Church HTTPS URLs, extracts the
single main article, preserves heading/list/link structure, drops executable/media elements,
and refuses empty or oversized results. It keeps original HTML and a readable Markdown artifact.
Fixture transports remain test-only. Redirects cannot escape the approved host/scheme.

Status schema `tided.upkeep-status/v1` contains `connectionId`, `name`, `mode`, `paused`,
`intervalSeconds`, `heartbeatAt`, `lastRunAt`, `nextRunAt` and `sources`. Per-source fields:
`id`, `notePath`, `url`, `state`, `lastAttemptAt`, `lastSuccessAt`, `lastChangedAt`,
`sourceVersion`, `capturePath`, `captureSha256`, `readablePath`, and `error` when present.
Times are RFC3339 UTC. Unknown timestamps are omitted. `sourceVersion` is a SHA-256 digest of
the extracted readable article; raw-response hashes remain separate. Baselines do not invent
a previous change time. An unchanged successful check updates its observation time only.

`current` means successful acquisition, not successful application in Oakfall. The consumer
records the acknowledged source version, managed-body baseline and local revision separately
in `applied.json`. The keeper does not write that file. If Oakfall is closed, evidence remains
available for later revision-checked application. New bindings start pending, never current.

## Operations and lifecycle

`tided upkeep register -manifest PATH` validates the explicit source scope, persists a registry
entry in the existing keeper store and starts the existing daemon. It performs an initial check.
`check`, `status`, `pause`, and `resume` accept the same manifest argument. `list` reports the
registered upkeep tasks, including the separate consumer acknowledgement when present.
Oakfall writes atomic `requests/<requestId>.json` messages with schema
`tided.upkeep-request/v1`, `requestId`, `connectionId`, and operation `check`, `pause`, or `resume`.
The daemon processes pending messages in arrival order and writes `results/<requestId>.json`
with `completedAt`, `ok`, and an optional `error`. Completed request IDs are not replayed.
The interface accepts no shell command or arbitrary fetch task from source text.

The existing daemon checks due bindings each tick. Status is atomically replaced and mutation is
serialized by an OS advisory lock. A terminated process releases the lock; the next pass recovers
an incomplete check. Schedules and history survive process restarts. Installation as a login
service is a separate lifecycle action, not implied by creating a manifest. The first macOS
installation uses the existing daemon entry point. No language model is required for checks.

Checks run beside the daemon's fetches, one pass at a time. A pass opens files in folders the keeper
does not own, and that can wait without end: for a permission a person has to give, or for a cloud
folder to bring a file back. No fetch waits for it. Upkeep and the fetches do not know of each
other, so a site both of them read can get a request from each at the same moment. A pass that takes
longer than five minutes is named in `daemon.log` once, and the same fault in passes that follow each
other is written there once. A daemon that stops gives the running pass ten seconds to finish what it
is writing.

Paused tasks retain their sources and report paused state. Resume schedules an immediate check.
Failures retain previous content and source version. Finite run records report per-source results;
the standing task remains visible separately. Network reads, source counts, output size, redirects
and time are bounded. Fetches are serial with a host interval; robots policy is checked before
content retrieval. The network reads run in a `tided upkeep-worker` child process with a stripped
environment and no access to the store. The files of the bridge are read and written by the keeper.

## Verification required

Synthetic fixtures cover article structure and links, unchanged content with changed page chrome,
new versions, empty/malformed extraction, HTTP failure, size refusal, allowed URL scope, robots
disallow, path/symlink escape, pause/resume, scheduler restart, lock exclusion, atomic status and
source-note preservation. The gate is `hack/acceptance/upkeep.sh`. Run the existing M0/M1 gates
after integrating the daemon hook. Live verification enrolls only explicitly selected sources
and records successful website checks; it is separate from fixture acceptance.

Verified 2026-11-14: the bridge acceptance script, Go suite, and existing M0/M1 gates pass.
The first live binding acquired both selected official Handbook chapters, verified readable-file
hashes and advanced its daemon heartbeat after installation as a per-user macOS login service.
The desktop Jobs consumer is read-only: it distinguishes healthy scheduling from stale heartbeat,
and captured source versions from matching Oakfall application acknowledgements. It does not
claim that global integration Settings or generic source enrollment are implemented.

Verified in the installed desktop UI on 2026-11-14: Jobs → Reference upkeep displayed the
registered daily task, two selected sources, last/next run times, a healthy scheduled state,
and matching applied acknowledgements for both references. The paired consumer completed live
Check now, Pause and Resume requests; the connection was left resumed.

## Documentation review — 2026-11-18

**Verified by read-only `upkeep list` inspection:** acquisition records are successful for the
two enrolled references, but one consumer acknowledgement now reports a local wrapper conflict.
Matching source-version hashes do not cancel a conflict. The earlier installed-app verification
remains dated evidence; this review did not reset a baseline or perform a new website check.

**Verified by source inspection:** `open` in `internal/upkeep/types.go` still validates every
configured `notePath`; it does not automatically follow a consumer's stable-ID rename. A missing
path can prevent the connection from opening. `Register` in `internal/upkeep/runner.go` retains
the absolute manifest path. Moving or copying the project therefore does not provide automatic
relocation, device adoption or scheduler election. A heartbeat copied through a drive is not
proof of a local keeper. This remains a single-machine implementation.
