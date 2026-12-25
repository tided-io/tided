# Keeper-side driver gate and operator robots opt-out

> Status: implemented in M2.9 (`internal/fetch/gate.go`, `internal/fetch/robotspolicy.go`,
> `hack/acceptance/driver_gate.sh`). Decision:
> [DR-011](../decisions/DR-011-keeper-driver-gate-and-robots-opt-out.md). Extends DESIGN.md §5.5
> and [pluggable-drivers.md](pluggable-drivers.md).

## 1. Problem

`robots.txt` and per-origin pacing were enforced inside the built-in worker only. An external
driver (`driver = "<slug>"`) was started straight from `fetch.RunWorker`, so whether a fetch was
polite depended on code in the driver. Verified 2026-12-25: the open `cdp` and `playwright` drivers
enforce neither.

## 2. Goals and non-goals

Goals:

- One enforcement point that no driver can skip.
- An explicit operator opt-out for `robots.txt`, visible wherever the content is read.
- No new way for a manifest, a page or a model to change fetch policy.

Non-goals:

- Changing the user agent, the byte ceilings or the SSRF guard.
- Gating the hops a browser follows after its first navigation.
- Any block-evasion feature. A source that refuses the request is reported as refused.

## 3. Shape

### 3.1 The precheck request

`WorkerRequest` gains `precheck` (bool). The built-in worker answers a precheck without fetching
the source: it resolves the `robots.txt` verdict for the source URL through the same
`Client.RobotsInfo` code the fetch paths use and returns it in `WorkerResponse.robots`:

```json
{
  "robots": {
    "origin": "https://example.org",
    "allowed": true,
    "outcome": "explicit_allow",
    "status": 200,
    "crawl_delay_ms": 0,
    "policy": ""
  }
}
```

`outcome` uses the existing vocabulary (`explicit_allow`, `explicit_disallow`, `absent`,
`html_non_robots`, `http_error`, `network_error`). A verdict the worker cannot reach (`http_error`,
`network_error`, a `Crawl-delay` over the limit) is returned as `error`, exactly as a fetch would
fail.

### 3.2 The gate

`fetch.RunWorker` runs the gate when, and only when, the request resolves to an external driver:

1. Parse the source URL and validate its host with `netguard.ValidateHost`. A source that is not
   an `http` or `https` URL has no `robots.txt` to consult and passes untouched.
2. Read the operator opt-out. An invalid value is an error (§3.4).
3. If the host is not opted out, run the precheck in a built-in worker child. A disallowed source
   returns `<url>: disallowed by robots.txt`, the text the built-in paths return, so escalation and
   relocation logic treat both the same.
4. Acquire the per-origin slot and wait out the interval: `host_interval_ms` or
   `DefaultMinInterval`, raised to the verdict's `Crawl-delay`; `max_concurrent` or
   `DefaultMaxConcurrent`. The pacer lives in the keeper process, so it covers every module the
   daemon dispatches to that origin.
5. Start the driver. On return, set `robots_policy` on the response when step 3 was skipped.

`discover.RunWorker` applies steps 1 to 3 to each seed URL before it starts an external discovery
driver (`fetch.CheckExternalSource`). The check holds no pacing slot, so several seeds on one
origin are all answered before the driver starts.

The precheck always runs in a built-in worker child, never in the keeper:

| Caller | Precheck runner |
|---|---|
| `fetch.RunWorker` (one-shot `tided fetch <url>`, single-module fetch) | a single-shot `tided fetch-worker` child (`TIDED_WORKER_BIN` when set) |
| `WorkerPool.Do` (daemon, multi-module `tided sync` / `tided fetch`) | the pool's own warm worker for that origin, so the verdict comes from the same 15-minute compiled `robots.txt` cache every other fetch to that origin uses |

Tests answer prechecks in process by setting `fetch.PrecheckFunc`; production code leaves it nil.

The pacer (`originPacer`) keeps one record per origin: the start time granted to the latest
dispatch and the count in flight. Each caller is admitted against its own `max_concurrent`, and an
origin with nothing in flight is dropped after ten idle minutes, so a long-lived daemon holds
state only for origins it is dispatching to.

### 3.3 The opt-out

`TIDED_ROBOTS_OPT_OUT` is a comma-separated list. Each entry is one of:

| Entry | Matches |
|---|---|
| `example.org` | that host exactly |
| `*.example.org` | any subdomain of `example.org`, not `example.org` itself |
| `*` | every host |

Hosts compare case-insensitively, without port. The variable is forwarded to the built-in
`fetch-worker` and `discover-worker` children, where `Client.checkRobots` skips the check for a
matching host and records the skip for the request. It is not forwarded to `news-worker` or
`upkeep-worker`; those always enforce `robots.txt`.
`Client.RobotsInfo` still fetches and reports what `robots.txt` says, adds
`policy = "operator_opt_out"`, and reports `allowed = true` because that is the effective answer.

Nothing else reads it: no manifest key, no flag, no MCP argument, no request field.

### 3.4 Failing closed

An entry with a scheme, a path, a port, whitespace or an empty label is invalid. `RunWorker` and
the worker pool return `TIDED_ROBOTS_OPT_OUT: invalid entry "<entry>"` and do not fetch. A built-in
worker child that somehow receives an invalid value enforces `robots.txt` for every host.

### 3.5 Marking

| Surface | Field |
|---|---|
| `WorkerResponse` | `robots_policy` |
| `state.json` | `robots_policy` (policy in force at the last successful fetch or `304`) |
| `tided status` | `[robots:opt-out]` after the row; `robots_policy` in `-json` |
| read envelope (`tided read`, `tided_read`) | `robots_policy` |
| discovery report | `robots.policy` |

The field is omitted when `robots.txt` was enforced.

## 4. Compatibility

- All additions are optional JSON fields. Older drivers and readers ignore them.
- A driver that already enforces `robots.txt` keeps working; the source is checked twice.
- External drivers now cost one `robots.txt` lookup per dispatch. Through the worker pool the
  lookup is answered from the cache for 15 minutes per origin; a one-shot fetch makes one
  `robots.txt` request.
- The driver process receives `TIDED_ROBOTS_OPT_OUT` in its environment, so a driver that enforces
  `robots.txt` itself can apply the same host list.
- The gate covers the URL the keeper dispatches. Requests a browser makes after its first
  navigation (subresources, client-side redirects) stay the driver's responsibility.
- Existing modules with `driver = "<slug>"` on a host whose `robots.txt` disallows the path start
  failing with `disallowed by robots.txt`. That is the intended correction.

## 5. Test plan

- Parser table: exact, wildcard, `*`, case, invalid entries.
- `checkRobots` skips for an opted-out host and enforces for others; the request is marked.
- Gate: a disallowed source never starts the driver; an allowed one does; an opted-out one starts
  the driver without a `robots.txt` request and marks the response; an invalid value fails closed.
- Pacing: two dispatches to one origin are separated by the interval; `Crawl-delay` raises it; a
  second dispatch waits while the origin's slot is held; idle origins are dropped.
- Check-only path: two seeds on one origin are both answered and no pacing slot is taken.
- `hack/acceptance/driver_gate.sh`: a loopback site that disallows `/private/`, a recording fixture
  driver, and the four cases above end to end through `tided sync`, `tided status -json` and
  `tided read`.
