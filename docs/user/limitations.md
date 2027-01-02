# Limitations

TIDED is in pre-0.1 public development under Apache-2.0. This page lists every known behavioral boundary and
unfinished phase item so readers can judge what works today versus what remains planned.
[docs/PHASES.md](../PHASES.md) is authoritative for milestone state.

## Pre-launch and packaging

- **Pre-release distribution (`v0.1.0-rc.2`); signed macOS Developer ID cask pending lab.** Install
  today from source via `brew install tided-io/tided/tided` (source-build Formula, zero Gatekeeper
  prompt), build from source with Go 1.27+ (`CGO_ENABLED=0 go build -o ./tided ./cmd/tided`), or
  build local release archives with `sh hack/release.sh 0.1.0`. `tided install` / `tided uninstall`
  (per-user `launchd` / `systemd --user`), checksum-verified `install.sh`,
  `packaging/homebrew/Casks/tided.rb`, and `hack/release.sh` (with `xcrun notarytool` support) are
  shipped; Apple Developer ID signing/notarization of the binary cask and the manual fresh-macOS-VM
  Gatekeeper lab gate (`docs/findings-m3.md`) remain `pending lab` in M3.
- **Licence.** The repository carries the Apache-2.0 [`LICENSE`](../../LICENSE), [`NOTICE`](../../NOTICE),
  and [`CHANGELOG.md`](../../CHANGELOG.md) under
  [DR-003](../decisions/DR-003-open-source-scope-and-contracts.md).
- **Platform tiers (DR-002):** macOS (`darwin/arm64`) and Linux (`linux/amd64`) are tier 1 for the
  CLI, daemon, and MCP server; Windows (`windows/amd64`) is tier 2 (compiled in `sh hack/ci.sh`,
  best-effort HTTP fetching).

## Fetch isolation and acquisition boundaries

- **All network fetch paths run in isolated worker subprocesses.** Standard HTTP, rendered shapes,
  `shape = "news"` (`news-worker`), `tided upkeep` (`upkeep-worker`), and `tided discover`
  (`discover-worker`) execute inside stripped-env child processes with dial-time SSRF protection,
  corporate-root TLS CA loading (`SSL_CERT_FILE`/`SSL_CERT_DIR`), `R-38` env-var auth headers
  (stripped across cross-origin redirects), and canonical `TIDED/0.1 (+https://tided.io/bot)`
  User-Agent.
- **Warm pooled per-origin pacing (DR-010).** `tided daemon` and multi-module `tided sync` /
  `tided fetch` sweeps route requests by `FNV-1a(origin)` across `K` warm crash-isolated
  `fetch-worker -pool` processes so same-origin modules share HTTP/2 keep-alive, a 15m compiled
  `robots.txt` cache, and `host_interval` / `Crawl-delay` pacing.
- **`robots.txt` and pacing are enforced by the keeper for the URL it dispatches to any driver
  (DR-011).** An external `tided-driver-<slug>` is started only after the keeper has checked
  `robots.txt` for the dispatched URL and taken the per-origin pacing slot. The check covers that
  URL. Requests a driver makes beyond it (a browser's later navigations, the pages of a
  `shape = "pages"` walk, a discovery crawl, a redirect it follows) are not seen by the keeper; the
  driver contract requires the driver to check and pace them. The keeper's per-origin clock
  covers the checks and dispatches it makes for external drivers; a built-in fetch paces inside its
  own worker, so the two do not wait on each other. The operator of the machine
  can opt named hosts out with `TIDED_ROBOTS_OPT_OUT` (see
  [extending.md](extending.md#operator-robotstxt-opt-out)); a daemon started by `tided install`
  reads only `TIDED_HOME`, so the variable must be added to that unit by hand. The user agent,
  `host_interval`, `max_concurrent`, byte ceilings and the SSRF guard have no off switch.
  `TIDED_ALLOW_LOOPBACK=1` is a development switch that permits loopback addresses for fixtures on
  the same machine; private, link-local and metadata addresses stay blocked with it.
- **A web source is an absolute `http` or `https` URL with a host name and no embedded
  credentials (R-63).** `tided add` and manifest load refuse anything else. Send credentials with
  `headers_env`, never in the URL.
- **Built-in headless render (`driver = "chrome"`) reports no HTTP status; use `tided-driver-cdp` or
  `tided-driver-playwright` from `tided-io/tided-plugins` for real HTTP status checks, CSS selector
  waiting, and full-page PNG snapshots.** Built-in `chrome` fails closed with `errored: no browser`
  when absent. `tided-driver-browser` from `tided-io/tided-browser` also reports the HTTP status
  and waits for a selector; it returns text and the data a page loaded, and takes no screenshots.
  With the built-in browser `tided fetch -wait-selector` is refused, because it cannot wait for an
  element. Its `final_url` is the address it was asked for, also when a script on the page moved the
  reader on. Chrome makes a few small requests to Google of its own when it starts, such as one for
  the time. TIDED switches Chrome's updates off for a render and leaves these.
- **The built-in browser loads no images, media or fonts for the text of a page.** A script that
  writes a part of the text when an image has loaded, or has failed to load, does not write it. A
  screenshot has them.
- **The built-in browser follows a page so far and no further.** It loads six documents at most, and
  the same address twice at most (what a redirect leads to and a form the page posts are held to the
  six alone). It asks for 500 things, and waits 30 s for the page to load and then 10 s (or
  `render_wait` when that is longer) for answers that are still on their way. The page is then read
  as it stands, so what comes later is not in the text. A page whose data takes longer than 10 s
  needs a longer `render_wait`. A render ends as `timeout` after 45 s and `render_wait`.
- **A plain fetch reads the document. It loads no stylesheet and runs no script.** Text that only a
  stylesheet hides is in the stored page. Text the page marks `hidden` is in it when a script or a
  link on the page can show it, and is left out otherwise. What a script writes needs a browser.
- **A kept source has no title.** `tided fetch` and `tided_fetch` report the title of the page they
  read. A version in the store holds the files and their source without it.
- **Not every source has a date of its own.** `source_as_of` is missing for `shape = "pages"`,
  `"folder"` and `"news"`, for a page read in a browser, and for a source that gives none. It is the
  word of the source, and TIDED does not check it ([kept-sources.md](kept-sources.md#three-times)).
- **The `csv` reader cuts a long table.** It keeps the first `max_rows` rows, 10,000 unless it is set,
  and a read does not say that rows are missing.
- **One failed page of a site counts as removed.** With `shape = "pages"`, a page that does not answer
  in one check is missing from the version stored then, and `tided removals` lists it. The next check
  it answers brings it back, and the versions before keep its text.
- **A failed check leaves its error, not a record.** `tided status -json` lists the last five errors of
  a module until its next check succeeds. How often a source failed before that is not kept.
- **Unimplemented manifest features:**
  - `shape = "repo"` (git repository shape named in R-06) is not yet implemented.
  - `allow_fallback_mirror` and `policy_graph` under `[module.freshness]` are accepted and do nothing:
    a module has one source, and no other is tried when it fails.

## Read path and MCP boundaries

- **MCP `resources.subscribe` (`notifications/resources/updated`)** is wired in `internal/mcpserver`
  and polls subscribed modules for new versions while honoring `exposure = "structured"`.
- **`truncated` says that an answer is a part, not that more follows.** The last part of a long text
  read with `start` has `"truncated": true` too. The end is reached when `start` and the length of the
  part together make `bytes`.
- **`tokens_estimate` is an estimate**, never a tokenizer count ([docs/DESIGN.md](../DESIGN.md) §6.4; currently uncalibrated `bytes/4`).
- **Retained versions share deduplicated blobs (DR-010).** `keep_versions` (default `50`) bounds
  how many version manifests a module keeps, while identical file payloads are stored once under
  `<TIDED_HOME>/blobs/<sha[:2]>/<sha>`. Run `tided gc` periodically to remove unreferenced blobs
  older than the grace window. Retention runs after a stored fetch; an HTTP `304 Not Modified` poll
  does not prune.
- **Binary artifacts are intentionally withheld from text reads:** PDFs, archives, images, and
  what `shape = "raw"` or a local folder holds that is not UTF-8 (excluding `image/svg+xml`)
  return `"binary": true`, `"content": ""`, and `"tokens_estimate": 0` with exact `sha256`,
  `bytes`, `source`, and `content_type`. The text of a page, feed or file in an older encoding is
  converted to UTF-8 when it is fetched. `shape = "news"` reads pages and feeds in UTF-8 only.

## Local daemon and upkeep

- **Single-machine store only.** `tided upkeep` validates configured paths on the local machine
  and does not provide cross-device sync or automatic path-rename tracking
  ([docs/design/reference-upkeep.md](../design/reference-upkeep.md)).
- **Concurrent processes share the store through advisory locks on a local filesystem.** The
  daemon, any number of `tided mcp` servers, and the CLI may run at once: module `state.json`
  and the daily budget counters are updated under exclusive file locks (`flock(2)` on Unix,
  `LockFileEx` on Windows; `state.lock` per module and `<day>.json.lock` per harness) and replaced
  atomically (temp file, `fsync`, rename), so concurrent updates are not lost and a crash
  mid-write leaves the previous file intact. The budget check before a read and the charge after
  it are separate steps, so concurrent reads can overshoot `tokens_per_day` by the reads in flight.
- **A daemon that a command started for you stops when its store is removed.** `tided add`,
  `tided sync` and `tided upkeep register` start the daemon with `-stop-without-store` and
  return, so nobody supervises it. It holds open the store directory and the `daemon.lock` that
  command left in it, and checks between passes that both are still the ones it started with.
  When the directory was removed or replaced, or the lock file is gone or is another file, it
  says so in one line and exits; when either is missing as it starts, it does not start and
  makes nothing. That line goes to `daemon.log` in the store, so it is removed with the store.
  The check does not ask why: deleting or replacing `daemon.lock` in a store that is otherwise
  whole stops the daemon too, and so does putting another directory in the store's place.
  Nothing starts it again until the next `tided add`, `tided sync` or `tided upkeep register`.
  Stop the daemon before you remove its store when you can: a removal that runs while a pass is
  writing can fail with "Directory not empty" and leave the directory behind, holding what the
  pass wrote. A remover that carries on past that error, as `rm -rf` does, has taken the lock
  file, so the daemon stops after its current pass and the directory can then be removed. A
  remover that stops at its first error can leave the lock file, and the daemon with it. On
  Windows the files the daemon holds open keep the store from being removed or renamed while it
  runs, so the daemon is stopped first there. A daemon registered with `tided install`, or
  started without the flag, keeps running and uses the path again once a store is there. To
  stop a daemon a command started, end the process whose PID is in `daemon.pid` in the store.
- **A folder in iCloud is read by bringing its files back.** macOS can keep the content of a file in
  iCloud only. The service `tided install` registers asks for it when it reads such a file, so a
  folder module or a connected notes folder there is downloaded as it is read. A service that
  `v0.1.0-rc.2` or an earlier version registered does not ask, and the read fails with
  `resource deadlock avoided`: run `tided install` once more.
- **Local CLI, daemon, MCP server, and open `fetch-worker` drivers only.** External UI clients,
  cross-device sync, and custom drivers live outside this repository and attach strictly over the
  documented wire contracts ([DR-003](../decisions/DR-003-open-source-scope-and-contracts.md)).
