# DR-011: Keeper-side driver gate and operator robots opt-out

**Date:** 2026-12-25. **Status:** decided. **Maintainer:** veronaimars.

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

1. **The keeper gates every external driver.** Before `RunWorker` starts an external driver it
   asks a built-in `fetch-worker` child for a `robots.txt` verdict on the source (a `precheck`
   request, same isolation as any fetch), refuses a disallowed source with the same error text
   the built-in paths use, and then paces the dispatch per origin in the keeper (`host_interval`
   or the default interval, raised to any `Crawl-delay`; `max_concurrent` or the default limit).
   External discovery drivers get the same check on each seed URL.
2. **A driver cannot skip the gate.** Enforcement no longer depends on driver code. Drivers may
   still enforce their own limits; the contract wording moves from "must" to "may also".
3. **The opt-out is an operator setting.** `TIDED_ROBOTS_OPT_OUT` holds a comma-separated host
   list (`example.org`, `*.example.org`, or `*` for every host). For a matching host the keeper and
   the built-in worker skip the `robots.txt` check. Pacing, byte ceilings, SSRF checks and the user
   agent are unchanged.
4. **The opt-out is never set by content or by a model.** No `tided.toml` key, no CLI flag, no MCP
   tool argument and no worker request field can enable it. It is read from the environment of the
   process the operator starts. An agent that owns a shell can set environment variables, so the
   guard against quiet use is the mark in item 5, not secrecy.
5. **An opted-out fetch is marked.** The worker response, `state.json`, `tided status`, the read
   envelope and the discovery report carry `robots_policy = "operator_opt_out"` when a
   `robots.txt` check was skipped for the stored content.
6. **An invalid value fails closed.** A value that does not parse stops the fetch with an error
   naming the entry; it never widens to every host.

## Consequences

- §5.5 becomes true for every driver that ships in the open repositories.
- An external driver pays one extra `robots.txt` request per dispatch outside the warm pool. The
  check covers the source URL; hops a driver follows inside a browser are the driver's own, the
  same limit the built-in `--dump-dom` path already documents (§5.2).
- A source behind a challenge on `/robots.txt` fails closed for external drivers as it already does
  for the built-in paths, unless the operator opts that host out.
- Consumers that must not use opted-out content can filter on `robots_policy`.

## Alternatives considered

- **Patch each driver.** Leaves the next driver able to forget, and cannot cover private drivers.
- **A manifest key.** A cloned repository could then switch enforcement off on someone else's
  machine.
- **A per-call flag or MCP argument.** Puts the choice in the hands of whichever model is driving.
- **No opt-out.** Keeps the choice hidden in driver selection, which is where it was.
