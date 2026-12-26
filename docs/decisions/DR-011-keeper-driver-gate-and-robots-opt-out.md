# DR-011: Keeper-side driver gate and operator robots opt-out

**Date:** 2026-12-25. **Status:** decided. **Maintainer:** veronaimars.

Revised 2026-12-25 after an independent review of the first implementation. The review showed that
the gate let a source it could not parse through to the driver, that the verdict was taken on a
different spelling of the path than the one requested, and that the mark was kept per module
where content is read per version. Items 1, 2, 3 and 5 are tightened and item 7 is new.

## Question

Where are `robots.txt` and per-origin pacing enforced when a module selects an external
`fetch-worker` driver, and may an operator turn `robots.txt` enforcement off?

## Context

`docs/DESIGN.md` §5.5 says politeness is not optional in the open engine, and
`docs/design/pluggable-drivers.md` asks every custom driver to enforce `robots.txt`,
`host_interval_ms` and `max_concurrent` itself.

Verified 2026-12-25 by reading the code:

1. `fetch.RunWorker` resolved an external driver and started it with no `robots.txt` check and no
   pacing of its own (`internal/fetch/worker.go`).
2. The two open browser drivers (`tided-io/tided-plugins`, `drivers/cdp` and `drivers/playwright`)
   contain no `robots.txt` handling and never read `host_interval_ms` or `max_concurrent`.
3. The built-in HTTP and Chrome paths enforce both inside the worker (`internal/fetch/fetch.go`,
   `internal/fetch/render.go`).

A rule that each driver must remember to enforce is a rule that a new driver can forget. The
statement in §5.5 was true for the built-in paths only.

Operators also have sources where they hold permission, or where they accept responsibility for a
fetch that `robots.txt` refuses. Before this decision the only way to do that was to pick a driver
that happened not to check.

## Decision

1. **The keeper gates every binary that is not its own worker.** That is an external driver, and
   a worker put in place of the built-in one through `TIDED_WORKER_BIN`. Before `RunWorker` starts
   one, the keeper asks a `fetch-worker` child of its own executable for a `robots.txt` verdict on
   the source (a `precheck` request, same isolation as any fetch), refuses a disallowed source
   with the same error text the built-in paths use, and paces both the precheck and the dispatch
   per origin (`host_interval` or the default interval, raised to any `Crawl-delay`;
   `max_concurrent` or the default limit). External discovery drivers get the same gate on every
   seed URL. No setting chooses the binary that answers the precheck.
2. **A driver cannot skip the gate.** Whether a driver is started for a URL no longer depends on
   driver code. The driver is given the URL the keeper checked, with its host in ASCII, and a
   source the keeper cannot parse is refused before any process starts. The keeper sees the
   dispatched URL only. For every request beyond it (the pages of a `shape = "pages"` walk, a
   discovery crawl beyond its seeds, a redirect the driver follows) the driver contract keeps its
   "must": the driver checks `robots.txt` and paces those requests itself.
3. **The opt-out is an operator setting.** `TIDED_ROBOTS_OPT_OUT` holds a comma-separated host
   list (`example.org`, `*.example.org`, an IP literal, or `*` for every host). For a matching host
   the built-in worker and the keeper's gate skip the `robots.txt` check. The keeper's in-process
   clients, `news-worker` and `upkeep-worker` enforce `robots.txt` whatever the list holds.
   `host_interval`, `max_concurrent`, byte ceilings, SSRF checks and the user agent are unchanged.
   Because the skipped `robots.txt` request was also what resolved the name behind the dial guard,
   the gate resolves an opted-out host itself before it starts an external driver and refuses a
   name that points at a blocked address.
   A `Crawl-delay` is part of `robots.txt` and is not read for an opted-out host.
4. **The opt-out is never set by content or by a model.** No `tided.toml` key, no CLI flag, no MCP
   tool argument and no worker request field can enable it. It is read from the environment of the
   process the operator starts. An agent that owns a shell can set environment variables, so the
   guard against quiet use is the mark in item 5, not secrecy.
5. **An opted-out fetch is marked, per version.** The store records
   `robots_policy = "operator_opt_out"` on each version fetched with a `robots.txt` check skipped,
   and takes that value from the keeper alone: a driver cannot set it. Every way of reading that
   version reports it: `tided status`, the read envelope (latest, `version` and `as_of`),
   `tided versions`, `tided diff`, `tided removals`, `tided grep`, their MCP tools, a one-shot
   `tided fetch`, and the discovery report and feature row. The full table is in
   `docs/design/driver-gate-and-robots-opt-out.md` §3.7.
6. **An invalid value fails closed.** A value that does not parse stops the fetch with an error
   naming the entry; it never widens to every host.
7. **One reading of a URL.** A web source is an absolute `http` or `https` URL with a host name
   and no embedded credentials, defined once (`internal/weburl`) and applied at `tided add`, at
   manifest load, in the built-in fetch and in the gate. Its path is normalised (dot segments
   removed, escapes of unreserved characters decoded) before the `robots.txt` check and before the
   request, and the `robots.txt` matcher compares normalised paths (RFC 9309 §2.2.2), so one path
   has one verdict however it is spelled.

## Consequences

- §5.5 becomes true for every driver that ships in the open repositories.
- An external driver pays one extra `robots.txt` request per dispatch outside the warm pool, and
  every external dispatch waits its interval after that request: 250 ms by default, or the
  origin's `Crawl-delay`. The check covers the source URL; hops a driver follows inside a browser
  are the driver's own, the same limit the built-in `--dump-dom` path already documents (§5.2).
- The keeper's per-origin clock covers the prechecks and dispatches it makes through the gate. A
  built-in fetch paces inside its own worker. The two clocks are separate, so a built-in fetch
  does not wait on an external driver's dispatch to the same origin.
- A web module whose source the keeper cannot parse is refused at `tided add` and at manifest
  load. Before this it was stored and failed at fetch time.
- A source behind a challenge on `/robots.txt` fails closed for external drivers as it already does
  for the built-in paths, unless the operator opts that host out.
- Consumers that must not use opted-out content can filter on `robots_policy`, version by
  version.

## Alternatives considered

- **Patch each driver.** Leaves the next driver able to forget, and cannot cover private drivers.
- **A manifest key.** A cloned repository could then switch enforcement off on someone else's
  machine.
- **A per-call flag or MCP argument.** Puts the choice in the hands of whichever model is driving.
- **No opt-out.** Keeps the choice hidden in driver selection, which is where it was.
