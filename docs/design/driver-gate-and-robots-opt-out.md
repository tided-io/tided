# Keeper-side driver gate and operator robots opt-out

> Status: implemented in M2.9 (`internal/fetch/gate.go`, `internal/fetch/robotspolicy.go`,
> `internal/weburl`, `hack/acceptance/driver_gate.sh`). Decision:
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
- One reading of a URL: the string the keeper checks is the string that is fetched.
- An explicit operator opt-out for `robots.txt`, marked on the content it was used for.
- No new way for a manifest, a page or a model to change fetch policy.

Non-goals:

- Changing the user agent, the byte ceilings or the SSRF guard.
- Gating the hops a browser follows after its first navigation.
- Any block-evasion feature. A source that refuses the request is reported as refused.

## 3. Shape

### 3.1 One definition of a web address

`internal/weburl` holds the rule for a web address the keeper fetches: an absolute `http` or
`https` URL with a host name and no embedded credentials. `weburl.Parse` returns the form every
later step uses: scheme and host in lower case, the path with escapes of unreserved characters
decoded and dot segments removed (RFC 3986 §5.2.4 and §6.2.2), the query and the fragment as
written.

The same rule is applied wherever a source enters, so a source the keeper cannot check can be
neither kept nor dispatched:

| Where | A source that does not parse |
|---|---|
| `tided add` and every store write of a web module (`page`, `pages`, `raw`, `feed`, `json`, `links`, `components`) | refused: `source: <reason>` |
| `tided.toml` load | refused: `needs an http(s) source the keeper can parse` |
| built-in fetch, redirect hop, gate | typed `failed_config` with reason `invalid_request` |

The `robots.txt` matcher compares one spelling of a path (RFC 9309 §2.2.2). Rule patterns and
request paths both pass through `robots.NormalizePath` before they are compared: escapes of
unreserved characters are decoded, other escapes are written in upper-case hex, bytes outside ASCII
are escaped. `/%70rivate/x`, `/open/../private/x` and `/private/x` are one path to the check and
one path in the request.

A path with doubled slashes is requested as written, and it is allowed only when its merged
spelling is allowed too, because many servers serve `//private/x` as `/private/x`. An escaped
slash (`%2F`) is a different path by RFC 3986 and is compared as written. Rewrites a client cannot
know, such as path parameters or case-insensitive routing, are outside the check.

### 3.2 The precheck request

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

A precheck may carry further sources of the same origin in `precheck_sources`. The worker reads
that origin's `robots.txt` once and returns one verdict per source in `robots_all`, in the order
`source`, `precheck_sources`. Anything short of one verdict per source is no answer, and the
dispatch fails.

A precheck is always answered by the keeper's own code, in a child of the keeper's own executable:

| Caller | Precheck runner |
|---|---|
| `fetch.RunWorker` (one-shot `tided fetch <url>`, single-module fetch), `discover.RunWorker` | a single-shot `fetch-worker` child of the keeper's own executable |
| `WorkerPool.Do` (daemon, multi-module `tided sync` / `tided fetch`) | the pool's warm worker for that origin, which is the keeper's own executable, so the verdict comes from the same 15-minute compiled `robots.txt` cache every other fetch to that origin uses |

No environment variable, driver slug or caller-supplied path chooses that binary. The precheck is
keeper-internal: an external driver never receives a `precheck` request. Tests answer prechecks in
process through `fetch.StubPrecheck`, which takes a `testing.T` and restores the child when the
test ends.

### 3.3 The gate

The gate runs for every binary that is not the keeper's own worker:

- an external driver (`driver = "<slug>"`), however its path was found;
- a worker put in place of the built-in one through `TIDED_WORKER_BIN`, a hook the test suites use.

Steps, in order:

1. Read the operator opt-out. An invalid value is an error (§3.6).
2. Parse the source with the rule of §3.1. A source that does not parse is refused with
   `external driver source refused: <reason>` and nothing is started.
3. Validate the host with `netguard.ValidateHost`.
4. For an opted-out host, skip to step 6. No `robots.txt` request is made and the result is marked.
5. The precheck takes its turn on the origin's clock (§3.4), runs, and moves the clock when it
   returns. A disallowed source returns `<url>: disallowed by robots.txt`, the text the built-in
   paths return, so escalation and relocation logic treat both the same. A verdict that cannot be
   reached fails the dispatch.
6. Take one of the origin's in-flight slots and wait out the interval.
7. Start the binary with the normalised URL of step 2 as `source`. When it returns, the keeper sets
   the robots facts on the response. For an external driver, `robots_policy`, `robots` and
   `crawl_delay_ms` are replaced with the keeper's own. A replaced worker speaks the built-in
   worker's contract, so its own `operator_opt_out` mark is kept, the keeper's mark is added, any
   other value is dropped, and the larger `Crawl-delay` is kept.

`discover.RunWorker` puts every seed of an external discovery driver through the same gate
(`fetch.GateExternalSources`). Every seed is parsed and its host validated before any request is
made, so one bad seed refuses the run. The seeds are grouped by origin and each origin is asked
once: one precheck carries all of that origin's seeds and takes one turn on the origin's clock.
Each seed is replaced with its normalised form. One slot per distinct origin is taken, in sorted
order so two runs that share origins never wait on each other, and held until the driver exits.
`robots.policy` on the report is the keeper's, by the same rule as step 7.

### 3.4 Pacing

The keeper holds one clock per origin (`originPacer`). Two kinds of request move it: a `robots.txt`
precheck made by the gate, and the dispatch of an external driver or replaced worker. Each waits
its interval after the latest of them:

- The interval is `host_interval_ms`, or `DefaultMinInterval` (250 ms) when the request sets none.
- Once a precheck has read a `Crawl-delay` for the origin, every later precheck and dispatch to
  that origin waits at least that long. A precheck that fails read none and leaves the delay as it
  was.
- An origin is keyed in one spelling (`internal/weburl`): scheme and host in lower case, the
  default port, an empty port and the root dot dropped. `https://example.org:443/a` and
  `https://example.org/b` share one clock and one set of slots.
- The first dispatch to an origin is therefore spaced from the precheck that allowed it.
- `max_concurrent`, or `DefaultMaxConcurrent`, bounds the dispatches in flight per origin.
- A dispatch that is cancelled while it waits gives its turn back.
- An origin with nothing in flight is dropped after ten idle minutes, or after its longest interval
  when that is longer, so a daemon holds state only for origins it is dispatching to and never
  forgets an interval that is still running.

What this clock covers, stated exactly:

- It covers every precheck and every dispatch the keeper process makes through the gate, for every
  module the daemon sends to that origin.
- A built-in fetch paces inside the worker that makes it. The two clocks are separate: a built-in
  fetch does not wait on an external driver's dispatch to the same origin, and a precheck answered
  by a single-shot child is not spaced from a built-in request another worker has just made.
- For an opted-out host `robots.txt` is not read, so a `Crawl-delay` it carries is not applied.
  `host_interval_ms` and `max_concurrent` still are.
- One start of a discovery driver costs one `robots.txt` request per origin among its seeds.

### 3.5 The opt-out

`TIDED_ROBOTS_OPT_OUT` is a comma-separated list. Each entry is one of:

| Entry | Matches |
|---|---|
| `example.org` | that host exactly |
| `*.example.org` | any subdomain of `example.org`, not `example.org` itself |
| `192.0.2.7`, `[2001:db8::1]` | that address, in any spelling |
| `*` | every host |

Host names compare case-insensitively, without port, with or without a trailing dot. A name is
written in ASCII; an internationalised name is listed in its punycode form (`xn--...`). An IP
literal is compared as an address and only against listed addresses: a wildcard entry never covers
one.

Two host rules hold at the gate whatever the list says, because an external driver opens the URL
with a client the keeper cannot watch connect:

- The source's host is written in ASCII. A host in another script is mapped to ASCII by each client
  before it connects, so a host of circled or fullwidth digits, or one with a soft hyphen, can read
  as `127.0.0.1`, `169.254.169.254` or `localhost` to the driver while it reads as a harmless name
  to a lexical check. Such a source is refused before any driver is started.
- For an opted-out host the keeper resolves the name and refuses it when any address it resolves
  to is blocked by the network policy. With `robots.txt` enforced, the precheck's own request does
  this behind the dial guard; with it skipped, nothing else would.

The list is applied in two places:

- **Worker processes.** `fetch-worker`, the worker pool and `discover-worker` build their client
  with `fetch.NewWorkerClient`, where `Client.checkRobots` skips the check for a matching host and
  records the skip for the request. `Client.RobotsInfo` still reads `robots.txt` for discovery,
  reports what it says, adds `policy = "operator_opt_out"` and reports `allowed = true` because
  that is the effective answer.
- **The keeper's gate** (§3.3), in front of a binary that is not its own worker.

Every other client enforces `robots.txt` whatever the variable holds: the keeper's in-process
clients (`fetch.NewClient`, used by auto-relocation and the corridor watcher), `news-worker` and
`upkeep-worker`. The variable is forwarded to `fetch-worker` and `discover-worker` children and to
external drivers, and to no other child.

Nothing else sets it: no manifest key, no flag, no MCP argument, no request field.

### 3.6 Failing closed

An entry with a scheme, a path, a port, whitespace, an empty label or a character outside ASCII is
invalid, and so are an empty entry (a doubled or trailing comma), a dotted number that is not an
address, and a wildcard over a numeric name such as `*.0.0.1`. Every fetch the list could apply to
stops: `RunWorker` and the worker pool return `TIDED_ROBOTS_OPT_OUT: invalid entry "<entry>"` and
do not fetch, and a worker child that receives an invalid value answers every request with the
same error and fetches nothing. The paths that never apply the list (§3.5) do not read it and keep
enforcing `robots.txt`.

### 3.7 Marking

`robots_policy` is `operator_opt_out` when a `robots.txt` check was skipped for the content, and
omitted when `robots.txt` was enforced. The store records it per version, and it accepts no other
value from any caller.

| Surface | Where the mark appears |
|---|---|
| `WorkerResponse` | `robots_policy` |
| `state.json`, `tided status` | `robots_policy` of the newest version; `[robots:opt-out]` after the table row |
| a stored version (`index.json`) | `robots_policy` of the fetch that produced that version or last confirmed it |
| `tided read`, `tided_read` | `robots_policy` of the version that is served: the newest, or the one named by `version` or `as_of` |
| `tided versions`, `tided_versions` | `robots_policy` per version; a `ROBOTS` column in the table when a listed version is marked |
| `tided diff`, `tided_diff` | `robots_policy` when either compared version is marked; one line above the text diff |
| `tided removals`, `tided_removals` | `robots_policy` of the version the item was removed from |
| `tided grep`, `tided_grep` | `robots_policy=operator_opt_out` in the header line |
| `tided fetch <url>` | `robots_policy` in `-json`; one `fetch: robots_policy=operator_opt_out` line on stderr without it |
| discovery report | `robots.policy`, set when any fetch of the run skipped a check |
| discovery feature row | circumstance `robots_policy`: `enforced` or `operator_opt_out` |

A fetch that returns the bytes already stored, or a `304`, confirms the newest version and that
version takes the policy of the confirming fetch. Older versions keep the policy they were stored
with.

## 4. Compatibility

- All additions are optional JSON fields. Older drivers and readers ignore them.
- A driver that already enforces `robots.txt` keeps working; the source is checked twice.
- A driver receives the normalised URL. A driver that compared `source` byte for byte with the
  manifest value sees the normalised spelling.
- A web module whose source the keeper cannot parse is refused at `tided add` and at manifest load.
  Before this such a source was stored and failed at fetch time.
- External drivers now cost one `robots.txt` lookup per dispatch. Through the worker pool the
  lookup is answered from the cache for 15 minutes per origin; a one-shot fetch makes one
  `robots.txt` request.
- Every external dispatch waits its interval after its precheck: 250 ms by default, or the
  origin's `Crawl-delay`.
- The driver process receives `TIDED_ROBOTS_OPT_OUT` in its environment, so a driver that enforces
  `robots.txt` itself can apply the same host list.
- The gate covers the URL the keeper dispatches. Requests a browser makes after its first
  navigation (subresources, client-side redirects) stay the driver's responsibility.
- Existing modules with `driver = "<slug>"` on a host whose `robots.txt` disallows the path start
  failing with `disallowed by robots.txt`. That is the intended correction.

## 5. Test plan

- Web address rule: credentials, missing host, other schemes and bad escapes are refused; case,
  dot segments and unreserved escapes are normalised (`internal/weburl`).
- `robots.txt` matcher: one verdict for every spelling of a path (`internal/robots`).
- Opt-out parser: exact, wildcard, `*`, case, trailing dot, addresses in several spellings,
  punycode names, invalid entries.
- `checkRobots` skips for an opted-out host and enforces for others; the request is marked. Only a
  worker client applies the list.
- Gate: a disallowed source never starts the driver; one driver start reads each origin's
  `robots.txt` once; an allowed source starts the driver, which receives the normalised URL; an opted-out one starts the driver without a `robots.txt` request and marks the
  response; an unparseable source is refused; an invalid opt-out value fails closed; a driver
  cannot set the robots facts.
- Precheck: answered by a real child of the keeper's executable, through the pool and single-shot;
  a replaced worker is gated and never answers a precheck.
- Pacing: dispatches to one origin are separated by the interval; `Crawl-delay` raises it; the
  first dispatch is spaced from the precheck; a second dispatch waits while the slot is held; a
  cancelled wait gives its turn back; an origin is kept for its longest interval; several sources
  take one slot per origin in one order.
- Marking: the store records the policy per version and keeps only the keeper's mark; every MCP
  tool and CLI command in §3.7 carries it; a discovery report is marked for any opted-out seed.
- `hack/acceptance/driver_gate.sh`: a loopback site that disallows `/private/`, a recording fixture
  driver, and the cases above end to end through `tided sync`, `tided fetch`, `tided add`,
  `tided status`, `tided read`, `tided versions`, `tided diff` and `tided grep`.
