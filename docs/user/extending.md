<!-- markframe:block:sec-ext:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="../../brand/readme/extending/section-sec-ext.svg"/><source media="(prefers-color-scheme: light)" srcset="../../brand/readme/extending/section-sec-ext-light.svg"/><img src="../../brand/readme/extending/section-sec-ext.svg" width="100%" alt="01 -- Extending the TIDED Crawler Core"/></picture>
</p>
<!-- markframe:block:sec-ext:end -->

TIDED is built as a modular local substrate: **data freshness and bounded reads** stay in the
keeper daemon, while **acquisition, structural observation, skills, and policy decisions** attach
through explicit, open contracts ([DR-003](../decisions/DR-003-open-source-scope-and-contracts.md),
[DR-006](../decisions/DR-006-structural-capture-and-policy-export.md)).

<!-- markframe:block:seams-layers:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="../../brand/readme/extending/diagram-seams-layers.svg"/><source media="(prefers-color-scheme: light)" srcset="../../brand/readme/extending/diagram-seams-layers-light.svg"/><img src="../../brand/readme/extending/diagram-seams-layers.svg" width="100%" alt="TIDED · MODULAR EXTENSION STACK -- MODULES &amp; TIMERS / MODES &amp; TOOLS / EXTERNAL DRIVERS / SKILLS &amp; GATES"/></picture>
</p>
<!-- markframe:block:seams-layers:end -->

<!-- markframe:block:template-callout:start -->
<p align="center">
  <a href="#5-adding-agent-skills-tided-mcp">
    <picture><source media="(prefers-color-scheme: dark)" srcset="../../brand/readme/extending/callout-template-callout.svg"/><source media="(prefers-color-scheme: light)" srcset="../../brand/readme/extending/callout-template-callout-light.svg"/><img src="../../brand/readme/extending/callout-template-callout.svg" width="100%" alt="TIP: Start from the runnable Crawler Core Template"/></picture>
  </a>
</p>
<!-- markframe:block:template-callout:end -->

Browse the runnable starter bundle directly in [examples/crawler-core-template/](../../examples/crawler-core-template/).

## 1. Modules and Timers (`tided.toml`)

Every tracked source is a `[[module]]` block with explicit timing, lens, and opt-in tool controls:

<!-- markframe:block:knobs-spec:start -->
<p align="center">
  <picture><source media="(prefers-color-scheme: dark)" srcset="../../brand/readme/extending/table-knobs-spec.svg"/><source media="(prefers-color-scheme: light)" srcset="../../brand/readme/extending/table-knobs-spec-light.svg"/><img src="../../brand/readme/extending/table-knobs-spec.svg" width="100%" alt="TABLE 1 — DECLARATIVE TIMING, LENS &amp; CAPTURE KNOBS IN TIDED.TOML"/></picture>
</p>

<details>
<summary>Copy as Markdown</summary>

| Key | Behavior | Default / Bounds |
| :--- | :--- | ---: |
| `schedule` (Freshness window) | Marks stale:true and triggers keeper refetch | 1h (10s folder) |
| `host_interval` (Origin pacing) | Minimum delay between requests; raised by robots.txt | 250ms min |
| `render_wait` (JS settle cap) | Forwarded to Chrome virtual time and external drivers | 0s..60s (5s) |
| `parsers` (HTML5 lenses) | Unrequested lenses export JSON null, never 0 | all &#124; subset |
| `tools` (Opt-in probes) | redirect_trace (<=5 hops, no downgrade) & screenshot | off by default |

<sub>TABLE 1 — DECLARATIVE TIMING, LENS & CAPTURE KNOBS IN TIDED.TOML</sub>

</details>
<!-- markframe:block:knobs-spec:end -->

## 2. Observation Modes and Parser Lenses

Separate *how* a source is stored (`capture`) from *which structural lenses* inspect it (`shape`,
`parsers`):

- **`shape = "components"`** (or offline **`tided parse`**) extracts clean-room HTML5 structure
  (`tided.page-components/v1`, [page-components.md](../design/page-components.md)) with exact
  `[byte_start, byte_end)` source spans, inline phrase recovery, redacted controls, frame gaps, and
  non-executing static JS lexical syntax.
- **`parsers = [...]`** toggles individual observation lenses (`all`, `text`, `links`, `controls`,
  `frames`, `scripts`, `script_syntax`, `tables`, `media`). Any disabled lens records
  `not_requested` and exports JSON `null` in `tided features` — never `"0"`.
- **`capture = "snapshot" | "package" | "screenshot"`** selects single-projection storage
  (`snapshot`, default), atomic multi-file capture (`package`: `index`, `raw.html`,
  `components.json`, `links.txt`, optional `redirects.json`, optional `screenshot.png`), or
  viewport PNG capture (`screenshot`, fail-closed when no browser is installed).

## 3. Opt-In Tools and the Basic Redirect Follower

Tools stay completely off unless declared so routine freshness fetches pay zero overhead
([crawler-core-modes.md](../design/crawler-core-modes.md)):

- **`tools = ["redirect_trace"]`** enables TIDED's built-in polite linear redirect follower
  (`tided.redirect-trace/v1` stored in `redirects.json`): follows RFC 9110 `3xx` hops up to 5
  hops, refuses `https`-to-`http` downgrades, records sorted `set_cookie_names` only (stripping all
  cookie values), and statically detects `<meta http-equiv="refresh">` and inline JS redirect
  patterns without executing JavaScript.
  A traced fetch stays on the page that declares a refresh and records it; a plain page fetch
  follows an instant one as a redirect ([typed-fetch-results.md](../design/typed-fetch-results.md) §3.8).
- **`tools = ["screenshot"]`** attaches a viewport PNG (`screenshot.png`) alongside a `snapshot` or
  `package` capture without concatenating binary bytes into default text reads.

### Linking external open-source tools (credit & ecosystem boundaries)

TIDED intentionally keeps its built-in fetcher small, polite, and `CGO_ENABLED=0`. When you need
deeper browser scripting, specialized redirect/HTTP probing, or policy evaluation, wire dedicated
open-source projects into TIDED's open contracts:

- **Browser automation & lightweight headless engines:** Ready-to-use reference drivers live in
  [`tided-io/tided-plugins`](https://github.com/tided-io/tided-plugins): `drivers/cdp`
  (zero-dep pure-Go Chrome DevTools Protocol driver with real HTTP status detection, `render_wait`
  timers, CSS selector waiting, and viewport/full-page PNG snapshots) and `drivers/playwright`
  (isolated Node.js Playwright adapter with the same contract). Selenium or lightweight Rust/Zig
  headless engines attach identically via `driver = "<slug>"` (`tided-driver-<slug>` speaking
  `fetch-worker` JSON) without bundling Chromium or Node into TIDED.
- **A browser driver built for agent reads:**
  [`tided-io/tided-browser`](https://github.com/tided-io/tided-browser) ships
  `tided-driver-browser` (`driver = "browser"`, Rust, Apache-2.0). It returns a page as text with
  headings, lists and tables, or as a `package` with the rendered HTML, the links, the
  accessibility outline and the JSON the page loaded, and it reports the page's HTTP status. The
  engine reaches the network only through a proxy the driver runs for that fetch, which connects
  to public addresses and to hosts the page's own requests named. It takes no screenshots and
  offers no tools. Checked on macOS with Chrome; Linux has not been run.
- **One-shot isolated fetches & PNG snapshots:** Test any driver or save a PNG directly without
  creating a `tided.toml` store:
  `tided fetch https://example.com -driver cdp -render-wait 2500ms -wait-selector "main" -full-page -screenshot-out page.png`
  (or `-driver playwright`, or `-capture package -tools screenshot -out ./bundle/`; `-driver chrome`
  is built-in Chrome). `-wait-selector` needs an external driver or `-auto`: built-in Chrome
  prints the page once and cannot wait for an element, so the flag is refused with it.
- **One-shot reads that choose their own driver:** `tided fetch <url> -auto -json` fetches over
  HTTP and uses an installed browser driver only when the typed result calls for it (a script
  shell, an empty page, a `403`), once. The result names the `outcome`, the `reason` and the `next`
  step. See [local-models-and-agents.md](local-models-and-agents.md) §4.
- **BYOK seed search providers (`tided discover -query ... -search ...`):** built-in support for
  Brave Search API (`brave`), Google Programmable Search JSON API (`google`), and self-hosted
  SearXNG (`searxng`), plus custom adapters (`tided-search-<slug>` speaking `tided.search/v1`)
  for Tavily, Exa, Kagi, or internal enterprise directories. See
  [examples/crawler-core-template/search/template-search.sh](../../examples/crawler-core-template/search/template-search.sh)
  and [docs/design/discovery.md](../design/discovery.md).
- **HTTP & redirect inspection:** [curl](https://curl.se/) and
  [ProjectDiscovery httpx](https://github.com/projectdiscovery/httpx) for custom diagnostic
  wrappers behind a `tided-driver-<slug>` adapter.
- **Agent transport:** [Model Context Protocol (MCP)](https://modelcontextprotocol.io/) via
  `tided mcp`.
- **Formulaic policy gating:** [Graphula](https://github.com/Graphula-io/graphula) (`graphula/v1`)
  via `tided features` and `tided gate`.

## 4. Adding an External Driver (`tided-driver-<slug>`)

1. Copy [examples/crawler-core-template/drivers/template-driver.sh](../../examples/crawler-core-template/drivers/template-driver.sh).
2. Read one `WorkerRequest` JSON object from `stdin` and write one `WorkerResponse` JSON object to
   `stdout` ([pluggable-drivers.md](../design/pluggable-drivers.md)). Then end with exit status `0`,
   also when the answer is a failure: the output of a process that ends otherwise is not read.
3. Select `driver = "<slug>"` in `tided.toml` (strict slug `^[a-z0-9][a-z0-9_-]{0,31}$`) and
   register the executable via `$TIDED_DRIVER_<UPPER_SLUG>` or `tided-driver-<slug>` on `PATH`.
   `tided install` writes both, as its shell has them, into the service file of the daemon.
   TIDED runs your driver inside the same stripped-env (`$TIDED_HOME` withheld), empty temp-dir,
   bounded-pipe sandbox as the built-in worker.
4. The keeper checks `robots.txt` for the module's source and paces dispatches per origin before
   your driver starts, so a driver is never started for a URL `robots.txt` disallows. The keeper
   sees that one URL. A driver that requests more (the pages of a `shape = "pages"` walk, a
   discovery crawl beyond its seeds, a redirect it follows) must check `robots.txt` for each of
   those requests itself, and applies `host_interval_ms`, `max_concurrent` and `max_bytes` to them.
5. `source` arrives as the URL the keeper checked: an absolute `http` or `https` URL, scheme and
   host in lower case, the default port dropped, dot segments removed, escapes of unreserved
   characters decoded. The host is written in ASCII: a source whose host is in another script is
   refused before your driver starts, so list an internationalised name in its punycode form
   (`xn--...`). Fetch that string as given.
6. Send the keeper's user agent, `TIDED/0.1 (+https://tided.io/bot)`, on every request your driver
   makes to a site. The keeper read `robots.txt` as that client, and <https://tided.io/bot> tells
   a site's owner what it is.

### Operator `robots.txt` opt-out

`robots.txt` is enforced for every driver by default. The person who runs the machine can opt
named hosts out through one environment variable, read by the process they start:

```sh
# exact host, every subdomain of a domain, or every host
TIDED_ROBOTS_OPT_OUT="docs.example.org,*.example.net" tided sync
```

| Entry | Matches |
| :--- | :--- |
| `example.org` | that host exactly |
| `*.example.org` | any subdomain of `example.org`; list `example.org` too to include the apex |
| `192.0.2.7`, `[2001:db8::1]` | that address; a wildcard entry never covers an address |
| `*` | every host |

Write host names in ASCII. An internationalised name goes in its punycode form (`xn--...`).

- It is an environment variable only. A `tided.toml` key, a flag, an MCP argument or a driver
  request cannot set it, so a cloned repository or a model cannot turn enforcement off.
- Content fetched under it is marked per stored version: `robots_policy = "operator_opt_out"` in
  `tided status -json`, in the read envelope of that version, in `tided versions`, `tided diff`,
  `tided removals` and `tided grep`, and `[robots:opt-out]` in the `tided status` table. A one-shot
  `tided fetch <url>` carries it in `-json` and prints one `fetch: robots_policy=operator_opt_out`
  line on stderr without it. A version keeps its mark until a later fetch returns the same content
  with `robots.txt` enforced; a newer version has its own.
- An entry with a scheme, a path, a port, whitespace or an empty label, and a wildcard over a
  numeric name such as `*.0.0.1`, stop every fetch the list could apply to with
  `TIDED_ROBOTS_OPT_OUT: invalid entry "<entry>"`.
- A daemon that `tided sync` or `tided add` starts inherits the variable from that shell. `tided
  install` does not take it along; add the variable to that launchd or systemd unit to apply it
  there.
- `host_interval`, `max_concurrent`, the `TIDED/0.1 (+https://tided.io/bot)` user agent, byte
  ceilings and the SSRF guard stay on. For an external driver the keeper resolves an opted-out
  host itself and refuses a name that points at a loopback, private or metadata address, because
  the skipped `robots.txt` request was what resolved it otherwise. A `Crawl-delay` is part of
  `robots.txt`, so it is not read for an opted-out host. `shape = "news"`, `tided upkeep`,
  auto-relocation and the corridor watcher always enforce `robots.txt`.

## 5. Adding Agent Skills (`tided mcp`)

Skills stay decoupled from the keeper daemon so agents never gain crawl or store-write privileges
through a read endpoint:

- Install the portable multi-agent discovery & self-healing skill at
  [skills/tided-fetch/SKILL.md](../../skills/tided-fetch/SKILL.md) for reading one page, and
  [skills/tided-discover/SKILL.md](../../skills/tided-discover/SKILL.md) (works verbatim across
  Claude Code, Codex, and Antigravity; see [docs/user/local-models-and-agents.md](local-models-and-agents.md)
  for local Hugging Face / Ollama / `llama-server` / vLLM wiring) or start from
  [examples/crawler-core-template/skills/template-skill.md](../../examples/crawler-core-template/skills/template-skill.md).
- Connect Claude Code, Cursor, Codex, or a local model (`harness/toolcalls.py`) to `tided mcp`
  inside any project directory with a `tided.toml`.
- Every read returns `fresh_as_of`, `changed_since`, `stale`, `sha256`, `source`, `content_type`,
  `bytes`, `tokens_estimate`, and `truncated` under the project's `[budget]` ceilings.

## 6. Adding Formula Policy Gates (`tided features`, `tided gate`)

- Export deterministic JSONL features from any stored project:
  `tided features [-project P] [-module M] [-graph PATH]`.
- Evaluate or diff policy revisions with an operator-installed `graphula` binary:
  `tided gate -graph examples/policy-gate/escalation.graphula.json [-compare v2.json] -output decision`,
  or pipe stateless atomic discovery probes directly:
  `tided discover -mode probe -features <url> | tided gate -input - -graph examples/policy-gate/discovery-escalation.graphula.json -output action`.
- See [docs/design/formula-policy-gates.md](../design/formula-policy-gates.md) and
  [examples/policy-gate/](../../examples/policy-gate/).
