# Typed fetch results and gated escalation

> Status: implemented in M2.10 (`internal/fetch/outcome.go`, `internal/policy/escalation.go`,
> `cmd/tided/fetch_auto.go`, `hack/acceptance/fetch_outcomes.sh`). Implements the wire vocabulary of
> [fetch-outcomes-source-health.md](fetch-outcomes-source-health.md) §3.1; the health record, the
> silence signal and the manifest keys in that document stay proposed. Builds on
> [pluggable-drivers.md](pluggable-drivers.md), [discovery.md](discovery.md) and
> [formula-policy-gates.md](formula-policy-gates.md).

## 1. Problem

A fetch that fails returns one free-text `error`. A caller that wants to act on it has to read the
sentence:

- `cmd/tided/recipe.go` decided whether to try a fallback driver by searching the error text for
  `"http 403"`, `"status 5"` and similar, and decided a page was a JavaScript shell by searching the
  body for a list of phrases.
- An agent that runs `tided fetch <url>` and gets `status 403` cannot tell a refusal from a rate
  limit from a missing browser, so it retries with another tool.
- One-shot `tided fetch <url>` never tries a second driver. Kept modules do, along the
  `fallback_drivers` the manifest declares, in a fixed order.

## 2. Goals and non-goals

Goals:

- Every worker response says what happened as data: `outcome`, `status`, `reason`.
- Reasons come from HTTP status codes, response headers, Go error types and counts taken from the
  document tree. No phrase lists.
- A caller is told the one next step: `next`.
- `tided fetch -auto` takes that step itself, bounded, and records each hop.

Non-goals:

- The per-source health record, the silence signal and the `terms` keys (still proposed).
- Recognising a specific vendor's challenge page. That needs a sample study first; until then a
  challenge is reported by what the server said (`forbidden`, `rate_limited`) or by structure
  (`thin_spa_shell`).
- Any step that works around a refusal. A source that says no is reported as refused.

## 3. Shape

### 3.1 Wire fields

`WorkerResponse` gains seven optional fields:

| Field | Meaning |
|---|---|
| `outcome` | one of the six values in §3.2 |
| `status` | HTTP status of the final response, when one was observed |
| `reason` | one value from §3.3; empty when `outcome` is `fetched` or `unchanged` |
| `retry_after_s` | seconds from a `Retry-After` header on `429` or `503`, at most one day |
| `signals` | counts the worker took from the response (§3.4) |
| `crawl_delay_ms` | the `robots.txt` `Crawl-delay` in force for the source origin, when there is one |
| `title` | the text of the page's first `<title>`, on one line; one longer than 300 characters is cut there and ends in `…`. Empty when the page has none or is no HTML, and when the built-in browser took a picture alone (`capture = "screenshot"`) |

The text TIDED makes of a page leaves its title out (`shape = "page"` strips the `<head>`), so a
reader who wanted it had to fetch the page once more. The drivers `cdp` and `playwright` put it above
their text as well. It is a field of its own because a title often changes
while the page does not (a count of messages, a clock), and in the text it would make a new version
of a kept page each time. The `<title>` of a drawing (`<svg>`) or of a `<template>` names something
else and is passed over.

The built-in worker always sets `outcome`. An external driver may set `outcome`, `status`, `reason`,
`retry_after_s`, `signals` and `title`. A driver that reports a failure without an `outcome` from the closed
set is classified by its `status` when it sends one (a `404` is `not_found`), and is otherwise
`failed_retryable` with `reason = "unclassified"`: error text alone never promotes a failure to
permanent. `robots_policy`, `robots` and `crawl_delay_ms` are keeper facts; the keeper replaces
whatever a driver put in them (DR-011).

Under `-auto` a browser driver that reports no title leaves the one the plain fetch read in place,
when both ended at the same address.
Without `-json`, `tided fetch` writes the title to stderr (`fetch: title=...`), and stdout holds the
page text alone.

On the keeper side a failed response becomes a `*fetch.FetchError` carrying the same fields, so
callers use `errors.As` and never parse the message. The message text is unchanged.

### 3.2 Outcomes

| Outcome | Meaning |
|---|---|
| `fetched` | content returned; the keeper decides `changed` or `unchanged` by content hash when it stores |
| `unchanged` | HTTP `304` against a validator the keeper sent |
| `incomplete` | content returned, and counts from the document say it is not the page (§3.4) |
| `failed_retryable` | transient; the same request may succeed later |
| `failed_permanent` | the source refused or the resource is not there |
| `failed_config` | a local cause the operator controls |

### 3.3 Reasons

| Reason | Outcome | From |
|---|---|---|
| `auth_required` | permanent | `401`, `407` |
| `forbidden` | permanent | `403` |
| `not_found` | permanent | `404` |
| `gone` | permanent | `410` |
| `legal_block` | permanent | `451` |
| `http_client_error` | permanent | any other `4xx` |
| `timeout` | retryable | `408`, a deadline, a transport timeout |
| `too_early` | retryable | `425` |
| `rate_limited` | retryable | `429` (`retry_after_s` when the header is present) |
| `server_error` | retryable | `5xx` |
| `dns_failure` | retryable | `*net.DNSError` |
| `connection_failed` | retryable | `*net.OpError` |
| `tls_failure` | permanent | certificate verification errors |
| `robots_disallow` | permanent | `robots.txt` disallows the path |
| `robots_unreachable` | retryable (`5xx`), permanent (other `4xx`) | `robots.txt` answered with a status that is not `2xx`, `404` or `410` |
| `crawl_delay_over_limit` | config | `Crawl-delay` above the accepted maximum |
| `redirect_refused` | permanent | loop, limit, missing `Location`, `https` to `http`, blocked target, redirect outside the origin of a `pages` walk; the same for the target of an instant HTML refresh (§3.8) |
| `blocked_host` | config | the SSRF guard (`netguard.BlockedError`) |
| `too_large` | config | body above `bytes_per_fetch`, in the worker or at the keeper's own ceiling |
| `no_browser` | config | `errored: no browser` (R-20) |
| `driver_unavailable` | config | external driver not installed, or a file that cannot be started |
| `invalid_request` | config | a request the keeper or the worker refuses before any fetch: a source that is not a web address (one that carries a user name is none, as the target of a redirect too), an unknown shape, a reader that is not installed, a parser that does not exist, an invalid `TIDED_ROBOTS_OPT_OUT`, a graph that cannot be evaluated, an element to wait for with no driver that can wait (§3.6) |
| `render_failed` | retryable | the browser process failed, the address brought no page (a download, or nothing at all), or the page led on to one that brought none |
| `thin_spa_shell` | incomplete | §3.4 |
| `empty_body` | incomplete | §3.4 |
| `content_type_mismatch` | incomplete | §3.4 |
| `below_min_bytes` | incomplete | module `min_content_bytes` (keeper side) |
| `unclassified` | retryable | anything else |

### 3.4 Signals

For a single-document fetch the worker reports what it counted:

```json
{
  "signals": {
    "source_content_type": "text/html",
    "html": { "visible_text_bytes": 61, "link_count": 0, "script_count": 4 }
  }
}
```

`html` is present only when the response was parsed as HTML. `visible_text_bytes` is the length of
the text `shape = "page"` keeps ([m2-fetch-isolation.md](m2-fetch-isolation.md) §3). What a
`<template>` holds is no part of the page, and its links and scripts are not counted. The
`incomplete` reasons are computed from these counts and nothing else, in this order:

1. `thin_spa_shell`: an unrendered HTML document with `visible_text_bytes < 400`, `link_count <= 2`
   and `script_count >= 1`, for `shape = "page"`, `"components"` or `"links"`. These are the
   thresholds `tided discover` already uses for `diagnosis.thin_spa_shell`. It is checked first
   because a script shell usually shapes to nothing, and the shell is the fact a caller can act on.
2. `empty_body`: the shaped content is empty or whitespace.
3. `content_type_mismatch`: a page-like shape and a response that is not text: its type is outside
   `text/*`, JSON, XML, XHTML, `+json`, `+xml` and JavaScript. A PDF asked for as a page is the
   usual case. JSON or a feed asked for as a page is readable text and is `fetched`.

A rendered document is never marked `thin_spa_shell`: the browser has already run, so a short page is
reported as it is. A page with scripts that also lists links, or a short page with no script, is
`fetched`.

`script_count` counts the scripts of a type a browser runs. Those are a `<script>` with no `type` or
an empty one, `module`, and the sixteen JavaScript media types of the
[MIME Sniffing standard](https://mimesniff.spec.whatwg.org/#javascript-mime-type), compared as a
whole: the [HTML standard](https://html.spec.whatwg.org/multipage/scripting.html#prepare-the-script-element)
takes any other value for data. `text/javascript; charset=utf-8` is such a value. A data block
(`application/json`, `application/ld+json`, any `+json` type, an import map, speculation rules) is
content the document already holds, so a short page that carries its facts as JSON-LD is `fetched`.
`tided discover` takes the same count for `diagnosis.thin_spa_shell`: without a script that runs,
nothing is left that could build the page.

### 3.5 `next`

`next` is computed by the keeper, which knows what was tried and what is installed. It is one token:

| `next` | When | `next_command` |
|---|---|---|
| `done` | `fetched` or `unchanged` | |
| `render` | a shell or an empty page from the HTTP driver, and the built-in browser is the first one that can answer | `tided fetch '<url>' -driver chrome -json` |
| `driver:<slug>` | the same, or a `403`, when an installed external browser driver is the first one that can answer (§3.6: after a failed fetch only a driver that reports the page's HTTP status counts) | `tided fetch '<url>' -driver <slug> -json` |
| `auto` | the same with no such browser: the feed and sitemap counts decide, and `-auto` reads them | `tided fetch '<url>' -auto -json` |
| `discover_surface` | the probe found a feed or a sitemap for the page | `tided discover -mode surface '<url>'` |
| `relocate` | `not_found`, `gone` | `tided discover -mode relocate '<url>'` |
| `reader:pdf` | `content_type_mismatch` on `application/pdf` | `tided fetch '<url>' -reader pdf` |
| `reshape:raw` | `content_type_mismatch` on other bytes | `tided fetch '<url>' -shape raw -out <file>` |
| `wait` | `rate_limited`, `too_early`; `retry_after_s` says how long when the source said | |
| `retry` | any other retryable failure, a `robots.txt` that answered with a server error included | |
| `fix_config` | a config failure, or a page that needs a browser on a machine with none that can answer and no feed or sitemap | |
| `stop` | a refusal the source or its `robots.txt` stated, a `403` with no other route, and an `incomplete` page the browser did not improve | |

`tided fetch <url> -json` prints the response with `driver`, `next`, and `next_command` when the
step is a `tided` command. A failed one-shot fetch with `-json` prints the same typed object on
stdout and exits non-zero. That holds for every exit: a command line the fetch refuses before any
request (a second address, flags that conflict, an output path that cannot be written, a graph
that cannot be evaluated) answers as `failed_config` with `next = fix_config`. Any argument of
`tided fetch` that is not a flag is read as the one address of this form, so a mistyped address is
refused as such and never starts the scheduled fetch of the whole store. Without `-json`, a result that is not `done` adds one line on stderr:

```text
fetch: outcome=failed_retryable reason=rate_limited status=429 retry_after_s=120 next=wait
```

A plain fetch computes `next` from the Go table (§3.6) and starts no extra process.

### 3.6 `tided fetch -auto`

`-auto` fetches with the HTTP driver first. A `fetched` or `unchanged` result ends there: one
`robots.txt` request and one page request, as today, and no policy process. Anything else is
decided, not laddered.

**A short pause.** A source that answers `429` or `503` can name the time to come back
(`Retry-After`). When that is at most 10 s, `-auto` waits it out and makes the same request once
more, and the second answer takes the place of the first: a page ends the run, and anything else is
decided as below. A `Crawl-delay` longer than the pause is kept instead, within the same 10 s. The
first hop says so in its `note` (`asked again after 3s`). A longer pause, a second one, and a
refusal that names no time are returned with `next = wait` or `retry`. The pause is kept here because
a language model without a shell has no way to wait. A fetch without `-auto` stays one request, and
its caller has the pause in `retry_after_s`.

**The policy** is `examples/policy-gate/fetch-escalation.graphula.json`, a `graphula/v1` graph
compiled into the binary. Its inputs:

| Input | Kind | Values |
|---|---|---|
| `fetch_outcome` | circumstance | §3.2 |
| `fetch_reason` | circumstance | §3.3 |
| `robots_outcome` | circumstance | the probe's vocabulary ([discovery.md](discovery.md)) |
| `browser_available` | circumstance | a browser driver that can answer for this result is installed: after a failed fetch one that reports the HTTP status of the page it loaded; when the caller named an element to wait for, one that can wait for it; for `shape = "components"` or `"links"`, one besides TIDED's own |
| `browser_tried` | circumstance | a browser fetch of this page already ran in this attempt |
| `feed_count`, `sitemap_count` | parameter | from the probe; JSON `null` until the probe has run |

Its one output, `action`, is the first matching case:

| Order | Case | Action |
|---|---|---|
| 1 | `fetched` or `unchanged` | `adopt_page` |
| 2 | `robots.txt` disallows the path | `stop_robots_disallow` |
| 3 | `robots.txt` could not be read | `inspect_robots_block` |
| 4 | `not_found`, `gone` | `run_relocate` |
| 5 | `rate_limited`, `too_early`, `server_error`, `timeout`, `dns_failure`, `connection_failed` | `backoff_retry` |
| 6 | `auth_required`, `legal_block`, `tls_failure`, `redirect_refused`, `http_client_error` | `stop_refused` |
| 7 | `content_type_mismatch` | `adopt_non_html` |
| 8 | any `failed_config` | `fix_config` |
| 9 | `thin_spa_shell`, `empty_body` or `forbidden`, a browser is installed and untried | `escalate_browser_driver` |
| 10 | the same reasons, `feed_count` unobserved | unresolved: `feed_count` |
| 11 | the same reasons, `feed_count >= 1` | `adopt_feed` |
| 12 | the same reasons, `sitemap_count` unobserved | unresolved: `sitemap_count` |
| 13 | the same reasons, `sitemap_count >= 1` | `run_surface` |
| 14 | `forbidden` (no browser that can answer is left and the probe found no other route) | `stop_refused` |
| 15 | the same reasons, the browser was tried | `keep_result` |
| 16 | the same reasons | `install_browser_driver` |
| default | | `keep_result` |

**Who decides.** With an operator-installed `graphula` binary (`TIDED_GRAPHULA_BIN` or `PATH`) the
graph is evaluated by the runner `tided gate` uses, and the hop records `by: "graph"`. `-graph
<file>` evaluates the operator's own `graphula/v1` graph in place of the shipped one. A named graph
is checked before any request: the file is read (a regular file of at most 1 MiB), the `graphula`
binary is found and one sample evaluation runs. A graph that fails there is `failed_config` and
nothing is fetched; one that fails later in a run ends it the same way with the hops so far. Without the binary, a Go
table that mirrors the shipped graph case for case decides (`internal/policy/escalation.go`,
`by: "table"`). A test holds the table equal to the graph on every combination of the declared
inputs, and against a real binary when `TIDED_REAL_GRAPHULA_BIN` names one.

**The loop.** Decide; then:

- An unresolved decision runs the probe once: `tided discover -mode probe` in the isolated discover
  worker (one `robots.txt` lookup, one request), for the fetch's `final_url`, or for the address
  that was asked when a failed fetch has none. It supplies `feed_count`, `sitemap_count` and
  `robots_outcome`, and the feeds and sitemaps it found are returned as `candidates`. The decision
  is taken again.
- `escalate_browser_driver` makes one fetch with the first installed browser driver that can
  answer: `browser`, then built-in `chrome`, `cdp`, `playwright`. The result replaces the HTTP
  result only when it is a fetched page with content, and then on one more condition: after an
  `incomplete` page it carries more content, and after a failed fetch it carries a `2xx` status of
  its own. A browser that read the same page shows that it is short, not unrendered, and the plain
  result is then `fetched`. The policy sees `browser_tried` and decides again.
- Any other action ends the run and becomes `next` (§3.5).

**The order of the drivers.** TIDED's own driver, `browser`, is started first. It reports the HTTP
status and the address of the page it loaded, and the built-in driver reports neither. It reads a
page as text, so it is left out for `shape = "components"` and `"links"`.

**A driver that is set aside.** A driver that turns the request down before it asks the site for
anything has not made the one browser fetch: `failed_config` with `invalid_request`,
`driver_unavailable` or `no_browser`, and no `status`. It does not serve what was asked, or it cannot
start. A driver that breaks off has not made it either: it ended by itself without an answer the
keeper reads ([pluggable-drivers.md](pluggable-drivers.md)). It may have asked the site already, so
the site can see the same request again from the next driver. After a `403` that is one request too
many, and there a driver that breaks off has made the fetch. The hop of a driver that is set aside
says so and quotes the driver, on one line and cut at 240 letters, and the next driver is started. A
driver that answered with any other failure, or that was stopped at its time limit, has made the
fetch. When every driver is set aside, no browser has read the page, and the decision goes on as it
does without one.

**Two readings of one page.** An external driver lays a page out its own way (a heading as
`# Title`), so two readings of a page's text are compared by their words, never by their layout.
More content is more words: a longer layout of a page is not more of it. The same page is the same
words in the same order. A browser that read less than the plain fetch shows nothing: the words that
are gone can be a line that a stylesheet hides, and as well the note that the page is loading, on a
page whose script got no further. A word is a run of letters and digits. In a script written without
spaces between words, such as Chinese, Japanese or Thai, each letter counts as one. What the other
shapes keep is data, and it is compared byte for byte and by its size. A short page that is neither
more nor the same, such as one that prints the time, stays `incomplete`, with the text the plain
fetch read.

**A `403`.** A refusal from the HTTP driver gets one browser attempt from a driver that reports
the HTTP status of the page it loaded. The built-in `chrome` driver reads the rendered DOM and has
no status channel: it would return the text of a refusal page as if it were the page, so it is not
started after a failed fetch. With no driver that can answer, the probe looks for a feed or a
sitemap, and without one the answer is `stop_refused`. A browser fetch is the same client in every
respect a site's policy speaks to: the same `robots.txt` check in the keeper before the driver
starts (DR-011), the same per-origin pacing, and the TIDED user agent. A second refusal is final.

**What the built-in browser does not report.** The built-in `chrome` driver gives no HTTP status,
and no address: its `final_url` is the address that was asked for, also when a script on the page
moved the reader on. The other browser drivers (`browser`, `cdp`, `playwright`) report both.

**An element to wait for.** `-wait-selector` names an element the page has to show before it is
read. Under `-auto` the selector travels with the browser fetch, and only a driver that can wait for
an element is started. The built-in `chrome` driver does not look for one, so it is left out, and
with no other driver installed the decision goes on as it does without a browser. When no driver
that can wait made the fetch (the plain fetch read the page, none is installed, or each one was set
aside), the last hop of the plain fetch says in its `note` that the element was not waited for.
Without `-auto` the flag needs an external driver (`-driver`). With the built-in browser or a plain
fetch it is `failed_config` with `invalid_request`, before any request: the selector is never
dropped without a word.

**What is never escalated.** A `429` or a `425` is a wait the source asked for: no browser and no
probe goes around it. An empty file of a shape that is not a rendered document (`raw`, `json`,
`feed`) ends at the fetch: a browser has nothing to add to it.

**Bounds.** At most four network steps: the HTTP fetch, the same fetch after a short pause, one
browser fetch and one probe. Each hop runs in its own child process, so the keeper keeps the gap
between them itself: the default host interval, or the `Crawl-delay` the first fetch reported in
`crawl_delay_ms` when that is longer.
Under the operator opt-out (DR-011) the probe reports the listed host as allowed, so the two robots
actions do not arise for it. A driver that was set aside adds one `robots.txt` read, which the
keeper makes before it starts any driver, and a page request only when it broke off after it had
asked.

Every step is recorded:

```json
{
  "outcome": "fetched",
  "driver": "cdp",
  "next": "done",
  "hops": [
    { "step": "fetch", "driver": "http", "outcome": "incomplete", "reason": "thin_spa_shell", "status": 200, "content_bytes": 1, "elapsed_ms": 41 },
    { "step": "decide", "by": "graph", "action": "escalate_browser_driver", "elapsed_ms": 9 },
    { "step": "fetch", "driver": "cdp", "outcome": "fetched", "content_bytes": 4812, "elapsed_ms": 1630 },
    { "step": "decide", "by": "graph", "action": "adopt_page", "elapsed_ms": 8 }
  ]
}
```

`-auto` chooses the driver itself, so it is used without `-driver`, `-render`, `-capture`, `-tools`,
`-reader` or `-screenshot-out`.

**Supplying another graph.** The shipped graph and its Go mirror are the default. The graph format
is the extension point: an operator supplies a different `graphula/v1` graph with `-graph` and the
keeper acts on the same closed set of actions. An action outside that set, or one that is not a
lowercase symbol, is reported as `next = "stop"` and never acted on; so is `adopt_page` for a fetch
that did not succeed.

### 3.7 Kept modules

`runFetchWithRecipeEscalation` keeps its behaviour and its manifest keys. Its two decisions now read
typed data:

- A failure escalates along `fallback_drivers` when it is retryable, `forbidden`, `no_browser` or
  `driver_unavailable`, and never for `not_found`, `gone`, the robots reasons, `blocked_host`,
  `redirect_refused`, `too_large`, `invalid_request`, `auth_required`, `legal_block`,
  `rate_limited` or `too_early`.
- A fallback is held to the rule of §3.6. After a failure the source or the network answered with,
  its result needs a `2xx` status of its own, and a driver that reports none is skipped. A primary
  driver that could not run (`no_browser`, `driver_unavailable`), or that read no page because its
  browser broke down or was led to an address that brought none (`render_failed`), has no answer of
  the source to go by, so any fallback may take its place.
- What stood in for a driver that cannot run on this machine (`no_browser`, `driver_unavailable`) is
  not learned: the next fetch starts with that driver again, be it the module's own, a learned or a
  pinned one. In place of the module's own driver, `tided recipe show` names both. In place of a
  learned or pinned one it goes on naming that one, and the module's own driver is asked last, so
  that a page it cannot read is asked for once. A browser that broke down may have asked for the
  page, and would again, so what reads the page in its place is learned.
- Two drivers can lay one page out differently. A kept page can then be stored as changed when
  another driver stands in, and once more when the module's own is back.
- A page a browser read the same (§3.6) is recorded with recipe origin `render_checked`,
  so the next sync does not start the browser for it again.
- A fallback driver the module names no wait for gets two seconds to render. TIDED's own `browser`
  driver gets none: it holds a page until it settles, and a wait it is given is the most it waits.
- Attempts on one origin keep the host interval between them.
- A thin shell is the `thin_spa_shell` signal from §3.4.

### 3.8 A redirect written in HTML

A page whose first readable `<meta http-equiv="refresh">` sends its reader to another document with
a delay of zero is a redirect, and the built-in HTTP fetch follows it as one more hop. The hop obeys
every rule a `3xx` does: the five-hop limit, the loop check, `robots.txt` for the target, no step
from `https` to `http`, the host guard and the fetch's `redirect_hosts`. `final_url` is the page it
led to. A target that is refused fails the fetch with the reason of the refusal (`redirect_refused`,
`robots_disallow`, `blocked_host`, or `invalid_request` for an address with a user name). Validators
are kept only from a response that arrived on the first hop, as before, so a page reached through a
refresh is fetched again each time.

The declaration is read the way the HTML standard's
[refresh steps](https://html.spec.whatwg.org/multipage/semantics.html#attr-meta-http-equiv-refresh)
read it, against the address of the first `<base href>` before it, with a backslash in front of the
query taken for a slash. The declaration is not followed when it has a delay of a second or more (a
page with a timer: it is read as it stands), when it names the document itself, however the address
is spelled (a reload), when it sits inside `<template>` (a part a script may copy, not part of the
page), or when it sits inside `<noscript>` (that one is for readers without scripts; the keeper
reads the page a browser with scripts is sent to). Neither is one whose address the keeper's own
reader does not take, also where a browser would follow it: `/100%`, whose `%` starts no escape.

No script runs in an HTTP fetch, so a redirect a script makes is not followed. A page that holds
nothing else counts as `thin_spa_shell` (§3.4), and its `next` names a browser driver, or `auto`
where none can answer.

The rule is for a fetch that reads an HTML document as a page: the shapes `page`, `pages`,
`components` and `links`. The document is one by its media type, or by how its text starts when the
source names no type, so a text that shows such a line in an example sends nobody anywhere. A fetch
that keeps the response itself stays on what the address returned: `shape = "raw"`, `"json"` and
`"feed"`, `capture = "package"`, and `tools = ["redirect_trace"]`, which records the declaration in
`meta_refresh_targets`. A module stored before this rule with validators from such a page keeps
answering `unchanged` until that page changes: the `304` carries no document to read.

## 4. Compatibility

- All wire additions are optional fields. A driver that omits them keeps working.
- Error messages are unchanged, so logs and `state.json` `errors` read as before.
- The phrase list is gone. A page it used to catch by phrase and that has links or 400 bytes of
  visible text is now stored as fetched; `min_content_bytes` remains the explicit per-module rule.
- A kept module whose driver reports a failure as error text alone is retried along
  `fallback_drivers`, where the old text search stopped on a message containing `404`. A driver
  that sends `status` or `outcome` is classified exactly.
- `tided fetch <url> -json` gains keys; the existing keys keep their names.

## 5. Test plan

- Classifier table over statuses 401, 403, 404, 407, 408, 410, 418, 425, 429 (with and without
  `Retry-After`), 451, 500, 503, plus deadline, refused connection, DNS failure, certificate
  errors, blocked host, oversize body, robots disallow, robots `403`, robots `503`, `Crawl-delay`
  over the limit, the redirect refusals, no browser, missing driver.
- Signals: thin shell, rich page, short page without scripts, script page with links, empty body,
  whitespace body, JSON and a feed served to `shape = "page"`, a PDF as page and as raw, a rendered
  short page, a page with data blocks, a template with scripts and links, every script type.
- Wire: a driver returning only `error`; only `error` and `status`; a typed failure; an `outcome`
  outside the set; a success outcome with an error; out-of-range `retry_after_s`; a driver that
  sets the robots facts.
- `next` table.
- The Go table equals the shipped graph on the full cross product of declared inputs; with
  `TIDED_REAL_GRAPHULA_BIN` the real binary is run on the same rows. The graph's declared reasons
  equal the fetcher's reason set.
- `-auto` flow with stubbed workers: clean page, shell with a browser, `403` twice, no browser with
  a feed, the one-request stops, a browser that adds nothing, one that reads the same page in its own
  layout, one that only lost the loading note, each way a driver is set aside, an element to wait for
  with and without a driver that can, conflicting flags, a named graph with no binary, pacing by host
  interval and by `Crawl-delay`, a short pause at its limit and past it, a second refusal, a run that
  ends in the pause.
- An instant refresh: how the declaration is read, which one counts, the base address, the rules of a
  redirect for its target, and the shapes that keep the response.
- `hack/acceptance/fetch_outcomes.sh` (gate M2.10): a loopback site with a refusing path, a
  rate-limited path, a missing path, a failing path, a script-only shell, a PDF and a page; `tided
  fetch -json` and `-auto` end to end with a fixture browser driver, request and driver-start
  counts asserted, and the same run through a real `graphula` binary when one is supplied.

## 6. Alternatives considered

- **Keep matching strings.** Drivers phrase errors freely, and the keeper already had two lists
  drifting apart.
- **A fixed HTTP, browser, driver ladder.** Tries a browser on a `404` and on a rate limit, and
  never finds the feed that makes the browser unnecessary.
- **Probe before every decision.** Costs a second request for a `404` or a `429`, where the typed
  result already decides. The graph asks for the probe's counts only in the cases that turn on them.
- **Reuse the discovery escalation graph.** Its inputs are the probe's; a fetch has already learned
  the status and the reason, and the two policies answer different questions. They share the action
  names where the action is the same.
- **Require `graphula`.** The decision would then be unavailable on a default install. The Go table
  is the same policy without the dependency; the graph is where an operator changes it.
