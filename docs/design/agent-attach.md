# Agent attachment: routing text, the opt-in fetch tool and the installer

> Status: design for M2.11 (R-64 to R-67). Decision record:
> [DR-012](../decisions/DR-012-opt-in-mcp-fetch-and-agent-attachment.md). Builds on
> [typed-fetch-results.md](typed-fetch-results.md) (M2.10),
> [driver-gate-and-robots-opt-out.md](driver-gate-and-robots-opt-out.md) (M2.9) and
> [DR-008](../decisions/DR-008-untrusted-content-mcp-envelope.md).

## 1. Problem

An agent needs a web page. It runs `curl`, receives a `403` or a page of script, and reports that
the page could not be read. TIDED was installed on the same machine and would have read the page,
or said precisely why not. Three things are missing:

- Nothing in the agent's context says TIDED exists or when to use it. `tided mcp` sends no server
  instructions and its tool descriptions describe mechanics.
- A model driven by a tool loop has no shell, and the server has no tool that reads a page nobody
  declared.
- Attaching TIDED to a harness means editing that harness's configuration by hand, differently for
  each one.

## 2. Goals and non-goals

Goals:

- An attached agent is told, in the server's own words, when to call each tool.
- An operator can let the server fetch one page per call, bounded and typed, with one flag.
- One command attaches TIDED to Claude Code, Codex and Antigravity, shows every change before it
  is written, and can be undone.
- The default server keeps its property: no path from it to the network, now held by a test.

Non-goals:

- A general browsing tool. `tided_fetch` reads one URL with `GET`.
- A way around a refusal. `robots.txt`, the user agent, pacing and every ceiling stay as they are.
- A search tool over MCP. Search stays a command the operator runs (`tided discover -query`).
- Managing a harness beyond TIDED's own entries.

## 3. Shape

### 3.1 What the default server may reach (R-64)

`internal/mcpserver` imports three packages of this module: `budget`, `envelope`, `store`. Before
this change the store's module type embedded `news.Config`, which made `internal/news` and through
it `internal/netguard` part of what the server package links; both import `net/http` and `os/exec`.

The news limits (`Config`, its defaults and its validation) move to the leaf package
`internal/newsconf`. `internal/news` keeps the name through a type alias, so no caller changes. The
store imports the leaf.

`internal/mcpserver/imports_test.go` then asserts, by parsing the import declarations of the
non-test files with `go/parser`:

1. The packages of this module that `internal/mcpserver` imports are exactly `budget`, `envelope`
   and `store`.
2. The packages of this module reachable from it are exactly the set the test lists.
3. None of those packages imports `net`, `net/http` or `os/exec`.

The test reads every file whatever its build constraints, so a platform-specific file cannot add an
import unseen. A failing assertion names the package and the import.

### 3.2 Routing text (R-64)

The server sets `instructions` in its `initialize` result. The text is built for the server as it
was started: it names the project, says what the tools answer from, and says how to read a page
that is not kept. With `-fetch` that sentence names `tided_fetch`; without it, the sentence names
the command `tided fetch <url> -auto -json`. The text stays under 2,000 bytes.

Each tool description gains the situation it is for:

| Tool | Call it when |
|---|---|
| `tided_list` | first, and to learn whether a page is already kept |
| `tided_read` | the task needs the content of a kept source; `start` continues a truncated answer |
| `tided_grep` | a fact, a version number or a heading has to be found before reading |
| `tided_versions` | the question is when something changed, or two captures are needed for a diff |
| `tided_diff` | the question is what changed between two captures |
| `tided_removals` | the question is what was withdrawn or deleted |
| `tided_fetch` | a page is not kept, or another fetch of it returned `403`, `429`, a challenge or a script shell |

All of this text says what to do and when. It is checked by a test that every description and the
instructions name a situation, and that the text holds none of the forbidding words `never`,
`don't`, `do not`, `must not`, `avoid`, `won't`, `shouldn't`, `cannot` or `can't`. The same check
runs over the `tided-fetch` skill and the rules block of §3.6.

### 3.3 `tided mcp -fetch` (R-65)

```
tided mcp [-project P] [-default-project P] [-framing M]
          [-fetch [-fetch-allow LIST] [-fetch-per-day N] [-fetch-ttl D] [-fetch-keep N]
                  [-fetch-driver NAME | -fetch-graph FILE]]
```

Without `-fetch` the server registers the six read tools and is built exactly as before. With it,
the command package hands the server one function, and the server registers a seventh tool:

```go
// internal/mcpserver
type Fetcher func(ctx context.Context, req FetchRequest) FetchAnswer
```

`FetchRequest` and `FetchAnswer` are plain structs declared in `internal/mcpserver`. The function is
implemented in `cmd/tided/mcp_fetch.go`. The server package gains no import, so §3.1 holds with and
without the flag.

**Input.**

| Field | Meaning |
|---|---|
| `url` | one absolute `http` or `https` URL, at most 2048 bytes, under the web address rule (R-63) |
| `start` | byte offset to continue from after a truncated answer; default 0 |
| `max_bytes` | most bytes of text to return in this call; the read ceilings of the project the server serves bound it (`bytes_per_read` and `tokens_per_read`, the same as for `tided_read`) |

There is no argument for a method, a header, a body, a driver, a render setting or a framing mode.

**Steps.** The handler runs these in order and stops at the first that answers:

1. Parse the URL with `weburl.Parse`. A URL that does not parse is answered
   `outcome = failed_config`, `reason = invalid_request`, `next = fix_config`, and is not echoed.
2. With `-fetch-allow`, check the host against the list. A host outside it is answered
   `refused = fetch_host_not_allowed` and nothing is requested.
3. Check the read budget of the project the server serves. The scratch project has no budget
   of its own: a fetched page is read for the served project, under its `[budget]`. When the
   harness has spent that project's `tokens_per_day`, no text could be returned, so the answer
   is `refused = tokens_per_day` and nothing is fetched or counted. The same check ends a
   continued read.
4. Look for the page in the scratch project (§3.4). A stored copy answers when the call continues
   it (`start > 0`), or when it was fetched within `-fetch-ttl`. Such an answer has `cached = true`
   and costs no fetch.
5. Take one fetch from the harness's daily count (`-fetch-per-day`, default 200). At the ceiling
   the answer is `refused = fetches_per_day`. A day count that is there and cannot be read is
   answered `refused = fetch_count_unavailable`, and its file is left as it is: a ceiling that
   started again whenever its file was damaged would not be one.
6. Wait for the origin's turn. Calls to one origin run one at a time and are spaced by the larger
   of 250 ms and the `Crawl-delay` the origin's `robots.txt` last gave. A wait above 10 s is
   answered `refused = origin_busy` with `retry_after_s`, and the count from step 5 is given back.
7. Fetch. Without a host list this is the `-auto` flow of M2.10: the HTTP fetch and, when the
   escalation policy says so, one browser fetch and one probe, each in an isolated worker behind
   the `robots.txt` gate. `-fetch-graph FILE` supplies the `graphula/v1` graph, as `-graph` does
   for `tided fetch -auto`. With a host list it is the built-in HTTP fetch alone, carrying the
   list (below). Either way a source that asks for a pause of at most 10 s is asked once more after
   it ([typed-fetch-results.md](typed-fetch-results.md) §3.6). That happens within the call and in
   the origin's turn, and the call counts as one fetch.
8. A `fetched` result is stored in the scratch project, with its `robots_policy` when a
   `robots.txt` check was skipped (DR-011). A `304` confirms the stored copy. Every other outcome
   stores nothing.

**One browser for every page.** With `-fetch-driver NAME` step 7 is one read with that browser
(`chrome`, or an installed driver such as `browser`, `cdp` or `playwright`) and no HTTP fetch before
it. This is slower for the pages an HTTP fetch would have read, and it spares a page that needs a
browser the first visit. The `robots.txt` gate, the pacing, the daily count and the answer from the
store stay the same. A short pause is waited out when the driver says how long the source asked for,
which `browser` does and `chrome`, `cdp` and `playwright` do not. A browser asks for the whole page
each time, so no validator is sent. The built-in `chrome` reports no HTTP status, so the text of a
refusal page is returned and stored as the page. The three drivers named above report a refusal as
one.

The server refuses to start with a name that is no driver, with `http`, and with `-fetch-allow` or
`-fetch-graph` beside the flag: a browser cannot be held to the list, and there is no step left to
choose. A browser that is not installed is reported with the page (`failed_config`,
`driver_unavailable` or `no_browser`), because a server that did not start would take the read tools
with it. `tided agent install` checks for it, while someone is there to read the answer, and says so
when an environment variable of its shell led to the browser: the server may not have that one.

**The host list.** `-fetch-allow` takes the grammar of the `robots.txt` opt-out list (DR-011 item
4): exact hosts, `*.domain`, IP literals, `*`. The parser is shared (`fetch.ParseHostList`). The
list travels to the worker as `redirect_hosts` on the request, and the built-in fetch checks the
host of the URL and of every redirect target against it before requesting it; a target outside
the list ends the fetch with `reason = redirect_refused`. A request that carries `redirect_hosts`
and names a browser or an external driver is refused before any process starts, because neither
can hold the rule. An invalid list stops the server at start. So does `-fetch-graph` together
with `-fetch-allow`, since the listed fetch takes no escalation step, and a `-fetch-graph` file
that fails the check `tided fetch -auto -graph` makes before any request (the file is read, the
`graphula` binary is found and one sample evaluation runs). A `-fetch-allow` that is given with
an empty value (a variable that was not set) also stops the server at start, with exit status 2:
a server asked to contain the tool never starts with no list.

**Answer.** Always DR-008 delimited framing, whatever `-framing` says for the read tools:

- Block 1, keeper facts as JSON. When a stored copy is read, this is the read envelope of that
  copy (`source`, `sha256`, `fresh_as_of`, `stale`, `robots_policy`, `bytes`, `truncated`,
  `tokens_estimate`, `delimiter_id`, ...) with one added object, `fetch`:

  | Field | Meaning |
  |---|---|
  | `outcome`, `status`, `reason`, `retry_after_s` | the typed result (M2.10) |
  | `next`, `next_command` | the one next step and, when there is one, the command for it |
  | `driver` | what produced the content: `http`, `chrome`, or a driver slug |
  | `cached` | answered from the scratch project without a fetch |
  | `redirected` | the content came from a URL other than the one requested |
  | `refused` | `fetch_host_not_allowed`, `tokens_per_day`, `fetches_per_day`, `origin_busy`, or `fetch_count_unavailable` when the day counter could not be read or written; every refusal but `origin_busy` has `next = stop` |
  | `fetches_today`, `fetches_per_day` | the harness's count and ceiling |
  | `more`, `next_start` | text follows the slice returned, and the offset to pass as `start` to read it |
  | `stored` | `unreadable` when the stored copy was removed between the fetch and the read; the caller fetches again |
  | `hops` | under the `-auto` flow, each step with its `driver`, `outcome`, `reason`, `status` |

  Without a stored copy Block 1 is the `fetch` object alone, with `schema` and `framing`.
- Block 2, the page text inside `<tided-data id="...">`, under a first line `title: ...` when the
  page has a title. Both are stored together, so a repeat call and a continued read find them
  too. The text is sliced by `start` and `max_bytes` and
  charged to the harness's read budget like any `tided_read`. The envelope's `truncated` is true
  for any slice that is not the whole text; `fetch.more` says whether text follows this slice.
- Block 3, when there is something to report: the final URL after a redirect and the feeds and
  sitemaps a probe found, one per line, inside a fence of their own. Their nonce is
  `fetch.locations_delimiter_id` in Block 1. These strings are written by the page and its server,
  so they stay out of Block 1.

Error text from a server or a driver stays out of the answer; `outcome` and `reason` carry the
cause. The answer is always a tool result, never a protocol error, so a model reads the reason.

**What stays as it is.** The request carries the identified `tided` user agent. `robots.txt` is
enforced, or skipped only for hosts in the operator's `TIDED_ROBOTS_OPT_OUT`, exactly as for any
fetch. The SSRF guard refuses loopback, private and metadata addresses. `bytes_per_fetch` bounds
the body. The tool has no way to change any of these.

**The channel.** A model that can call `tided_fetch` can put text it has read into a URL. The
default server has no such path. An operator turns the tool on for a harness whose model already
has a network tool, or for a tool-only model with `-fetch-allow` set to the hosts it should read.
The user guide says this next to the flag.

### 3.4 The scratch project (R-65)

Pages read through `tided_fetch` are modules of the project `tided-scratch`:

| Property | Value |
|---|---|
| Module name | a slug of the URL (letters and digits, other bytes as `-`, at most 48 bytes) plus 16 hex digits of the SHA-256 of the normalised URL |
| Shape, schedule | `page`; the schedule is `-fetch-ttl` (default 15m), so `stale` on a read means the copy is older than that |
| Versions kept | 1 |
| Pages kept | `-fetch-keep` (default 200); after a store, the least recently fetched beyond that are removed |

The name is reserved. `tided add -project tided-scratch` and a manifest naming it are refused, so
retention only ever removes pages the tool stored. `store.List("")`, which the daemon, `tided
fetch`, `tided sync` and `tided status` use for "every project", leaves the scratch project out: a
scratch page is refreshed when a caller asks for it again, and only then. `tided status -project
tided-scratch` and `tided read -project tided-scratch <module>` work as for any project.

`store.Remove(project, name)` is new. It renames the module directory to a hidden name in the
project directory, after which no reader resolves it, then deletes it and drops the project's
catalog cache. Listing skips directory names that begin with a dot. Blobs the removed versions held
are collected by `tided gc` like any unreferenced blob.

A server started with `-fetch` also serves the scratch project's modules to its read tools:
`tided_read`, `tided_grep` and the others resolve a module name in the server's project first and
in `tided-scratch` second, and `tided_list` shows scratch pages under their own heading. A model
can therefore search a page it fetched without fetching it again.

### 3.5 `tided mcp -default-project P` (R-66)

The project a server serves is resolved in this order:

1. `-project P`, when given.
2. The project of the `tided.toml` found from the working directory upward.
3. `-default-project P`, when given.
4. The working directory's name.

Step 3 is new. A registration made once at user level then serves the project of whichever
repository the harness is opened in, and a named project of the operator's choice everywhere
else. The resolved project is stated in the server instructions.

### 3.6 Skills and rules (R-67)

Two portable skills ship in `skills/` and are embedded in the binary (`skills/embed.go`):
`tided-discover` (existing) and `tided-fetch` (new). `tided-fetch` covers reading one page: which
call to make with and without the MCP tool, what each `next` value means, and what to do after
`curl` or `wget` came back blocked.

`tided agent rules` prints a short block for an instruction file (`AGENTS.md`, `CLAUDE.md`,
`GEMINI.md`). `tided agent rules -file PATH` writes it into that file between the markers
`<!-- tided:begin -->` and `<!-- tided:end -->`, replacing an earlier copy, with the diff and backup
of §3.8; `-remove` takes the block out and `-dry-run` prints the diff alone. The installer leaves
instruction files to this command: they are the user's own prose, and the server instructions and
the skill already reach the model without them.

### 3.7 `tided agent hook` (R-67)

A Claude Code hook command for `PostToolUse` and `PostToolUseFailure` on the `Bash` tool. It reads
the hook's JSON on stdin (at most 4 MiB) and writes at most one JSON object on stdout:

```json
{"hookSpecificOutput": {"hookEventName": "PostToolUseFailure", "additionalContext": "..."}}
```

It answers for one kind of command and stays silent for every other:

- The command line is one simple command: its words with quotes resolved, and nothing a shell
  acts on beyond that (a pipe, a list, a redirection, a substitution, a variable, a glob). A
  control character anywhere, inside quotes too, or a first word that assigns a variable
  (`NAME=value`) makes it something else: a quoted line break in a header value is a second
  header to `curl`, and an assignment makes the next word the program.
- The program is `curl` or `wget`, and every option is from a fixed list of options that change
  how the answer is shown, saved or timed. The request stays one GET of one URL with no
  credential: a header outside a short list of client headers (`Accept`, `User-Agent`, ...), a
  cookie, a user, a body, a method other than GET, a proxy, a config file, or any option the list
  does not hold, leaves the hook silent.
- The URL parses under R-63, is at most 2048 bytes, and its host is a name of several labels or an
  address the keeper would request. A single-label name and a loopback, private or metadata
  address are local to the machine, where the command's own result is the answer.
- The URL's query carries no credential, as far as its form shows: a parameter whose name holds
  `key`, `token`, `secret`, `sig`, `auth`, `pass`, `cred` or `session`, or a value of 32 bytes or
  more, leaves the hook silent. The keeper stores the address of every page it reads, so an
  address that holds a key is one the hook neither repeats nor routes there. The list is a guard
  over parameter names, like the header list above; a credential under another name, or in the
  path, is not seen.

For such a command it writes the object when one of these holds:

- the event is `PostToolUseFailure` and the user did not interrupt the call;
- the output holds an HTTP status line, and the last one has a status of 400 or above;
- the command asked for the status code as its whole `-w` format, and the code printed is 400 or
  above;
- the output is a whole HTML document (its end tag is present, so the harness did not cut it
  short) on which the thin-shell signal of M2.10 fires (script, link and visible-text counts, no
  phrase list).

The context names the URL as the keeper normalises it, shell-quoted, and gives the one call to
make. The hook always exits 0, so it cannot block a tool call, and it makes no network request.

### 3.8 `tided agent install` and `uninstall` (R-67)

```
tided agent install   claude|codex|antigravity|all [-scope user|project] [-dir DIR]
                      [-fetch] [-fetch-allow LIST | -fetch-driver NAME] [-default-project P]
                      [-skills=true] [-hook] [-bin PATH] [-dry-run]
tided agent uninstall claude|codex|antigravity|all [-scope user|project] [-dir DIR] [-dry-run]
tided agent status    [-scope user|project] [-dir DIR]
```

What is written, per harness:

| Harness | Scope | MCP registration | Skills | Hook |
|---|---|---|---|---|
| Claude Code | user | `claude mcp add --scope user tided -- <bin> mcp ...` | `~/.claude/skills/<name>/SKILL.md` | `~/.claude/settings.json` |
| Claude Code | project | `<dir>/.mcp.json`, member `mcpServers.tided` | `<dir>/.claude/skills/<name>/SKILL.md` | `<dir>/.claude/settings.json` |
| Codex | user | `~/.codex/config.toml`, table `[mcp_servers.tided]` | `~/.codex/skills/<name>/SKILL.md` | |
| Antigravity | user | `~/.gemini/config/mcp_config.json`, member `mcpServers.tided` | `~/.gemini/config/skills/<name>/SKILL.md` | |
| Antigravity | project | `<dir>/.agents/mcp_config.json`, member `mcpServers.tided` | `<dir>/.agents/skills/<name>/SKILL.md` | |

Claude Code keeps user-level registrations in a state file it rewrites while running, so that one
row goes through its own command; `claude` has to be on `PATH`, and the installer says so when it
is not. Codex has a user-level file only, and `-scope project` with `codex` is refused. `CODEX_HOME`
and `CLAUDE_CONFIG_DIR` relocate the respective directories when set.

Rules for every file write (`internal/attach`):

1. **Only TIDED's entry changes.** A JSON file is edited by position: the installer finds the
   byte range of the one member or array element it owns and replaces, inserts or deletes that
   range. A new member goes first in its object, and a new hook group first in its array, so no
   existing line gains or loses a comma. Every other byte, including key order, indentation, line
   endings and other servers' entries, is left as it was. Removing the entry is the inverse:
   it goes with the line start in front of it and the comma after it, so the entry below keeps
   its own indentation. Codex's `config.toml` is edited by its structure too, because
   `codex mcp add` rewrites that file and puts a new server's tables after the last one: the
   installer finds the `[mcp_servers.tided]` header, takes the lines from it through the last
   line of that table and of the tables under it, and replaces or deletes those. A file without
   the table gets it at its end after one blank line; a table that holds the command and the
   arguments asked for, and beside them nothing but the limits below, stays as it is written. A
   table that is replaced keeps the limits a person has set in it: whether the server is started
   (`enabled`), which of its tools the model gets (`enabled_tools`, `disabled_tools`) and which run
   without asking (`default_tools_approval_mode`, and what is under `tools`). The keys are those of
   Codex's [configuration reference](https://developers.openai.com/codex/config-reference), read on
   2026-12-28. Every other key goes, one that names a server elsewhere (`url`) included. A server
   that is switched off stays off, and the installer says so. An instruction file is edited between
   its markers. After a JSON or TOML edit the installer decodes the file before and after, takes
   TIDED's entry out of both, and writes only when the two are equal and the entry reads back
   as written.
2. **A file that cannot be understood is left alone.** JSON that does not parse (a comment or a
   trailing comma included), a byte order mark, a root that is not an object, a key on the path
   that occurs twice, a TOML file that does not parse, one whose `mcp_servers.tided` is written
   without a table header (a dotted key or an inline table), one whose `mcp_servers` gets its
   value before the first table header (an inline table is closed, and a header added after it
   makes a file Codex refuses to load), a marker with no partner, or a result that would not
   parse, ends that step with a message and no write. So does a file that changed between the
   read and the write.
3. **The diff is printed first.** It shows the text removed and added with the line of the
   original file each part starts on, and nothing around it: unchanged text on a changed line is
   an ellipsis, so a neighbouring entry's secret is not echoed even from a file kept on one line.
   An edit made in several places prints each place alone. A skill file that did not exist is
   reported by its line count.
4. **A backup is kept.** The file as it was is copied to `<file>.tided-bak-<UTC time>` with the same
   mode before the new content is renamed into place. A backup that is already there is never
   written over; a second one in the same second gets a numbered name. A file that did not exist
   has no backup, and is created private (`0600`) at user scope and `0644` in a project.
5. **A symlink is followed.** The file the link points at is the one edited, and the link stays.
   A skill directory that is itself a link is left alone and reported.
6. **`-dry-run` writes nothing** and prints the same diffs and commands.
7. **A second run prints `unchanged`** for every step and writes nothing.

`uninstall` removes the registration, the hook handlers that run `tided agent hook`, and each
skill file whose bytes equal the one TIDED ships; a skill the user edited stays and is named.
Objects and arrays the entries sat in stay, empty when TIDED's entry was all they held, because
the installer cannot know who created them. `status` prints, per harness and scope, whether the
registration, skills and hook are present, and for Codex whether the server is switched off.

A hook handler is TIDED's when its command is the three words `<program> agent hook`, the
program's file name is `tided`, and the first word is no variable assignment. `install -hook` therefore adds a hook only for such a `-bin`.

The Claude Code user-level registration is decided by reading `mcpServers.tided` in Claude Code's
state file and is changed only through `claude mcp remove` and `claude mcp add`. For Antigravity
at user scope a skill that already exists under `~/.agents/skills`, which that harness also reads,
is not written a second time.

`-bin` is the command the harness will run. By default a project registration names `tided` when
`PATH` resolves that to the running binary, so the checked-in file works on another machine; a
user registration names the path `PATH` resolves, which is a package manager's stable link;
otherwise it is the running binary's absolute path.

Codex may ask the user before it runs a tool of an added server, and a scripted `codex exec`, which
cannot ask, cancels the call. Codex's reference does not say so. It was seen on 2026-12-28 with Codex
CLI 0.180.0-alpha.5.1, in a `codex exec -s read-only` under a person's own settings: "MCP tool call
cancelled: interactive approval is unavailable in exec mode". The runs of the agent proof, which
leave a person's settings out and allow writing in the project, were not asked. An install that wrote
Codex's file says it in one line, and leaves the setting to Codex.

`install all -scope project` skips Codex with a line saying so. The exit status is 0 when every
step was done or already in place, 1 when a step was left alone or failed, and 2 for a command
line the installer does not accept.

### 3.9 Budget counter (R-65)

`internal/budget` adds a `fetches` field to the per-harness day file and one function,
`TakeFetch(harness, now, limit)`, which increments the count under the existing lock when it is
below the limit and reports the count either way, and `GiveBackFetch` for step 6 of §3.3. A day file that is there and does not read or parse is an
error to both, so the count is never taken as zero. The
harness name is the MCP client's declared name, the identity the read budget already uses.

## 4. Compatibility

- A server started without new flags offers the same six tools with the same inputs and outputs.
  It now sends `instructions`, and the tool descriptions are longer.
- `news.Config` is an alias of `newsconf.Config`; the JSON and TOML forms are unchanged.
- `store.List("")` leaves out `tided-scratch`. No such project exists before this change.
- `WorkerRequest` gains `redirect_hosts`. It is set only by `tided mcp -fetch -fetch-allow` and is
  never sent to an external driver.
- The budget day file gains `fetches`; older files read as zero.

## 5. Test plan

Go tests:

- `internal/mcpserver`: the import assertions of §3.1; instructions present, under 2,000 bytes,
  naming the project and the right way to fetch for each mode; six tools by default and seven
  with a fetcher; the fetch tool's answer framing, including a page whose text closes the fence,
  a final URL and candidates kept out of Block 1, and a refused answer; scratch modules readable
  through the read tools only when a fetcher is set.
- `internal/fetch`: `redirect_hosts` on the first URL and on a redirect, an open redirect on a
  listed host, the refusal of the combination with a browser or driver; `ParseHostList`.
- `internal/store`: `Remove`, listing while a removal is in progress, the scratch project left out
  of `List("")`, the reserved name refused by the manifest and by `add`.
- `internal/budget`: `TakeFetch` at and below the limit, concurrent takers, `GiveBackFetch`.
- `cmd/tided`: the handler's seven steps with the worker stubbed (cache hit, continuation, TTL
  expiry and `304`, the daily ceiling, origin spacing and `origin_busy`, the host list, retention);
  project resolution order; the `tided agent` command line and its exit statuses.
- `internal/attach`: the position editor on every layout of a JSON file (indent, tabs, CR LF, one
  line, empty containers) and on files it has to leave alone; the installer against temporary
  home directories (each harness and scope, dry run, second run, uninstall restoring the earlier
  bytes, an entry it did not write, symlinked files and skill directories, backups never written
  over, the diff holding no neighbouring text); the hook on recorded inputs.

`hack/acceptance/agent_attach.sh` (gate M2.11) runs the built binary against a loopback site and a
temporary home: the `initialize` result and tool list in both modes; `tided_fetch` on an allowed
page, a second call answered from the store with no new request, a continued read, a page
`robots.txt` disallows (no request for it), the host list with an open redirect, the daily
ceiling; `-default-project` from an empty directory; `install -dry-run` leaving the tree
byte-identical, `install`, a second `install`, and `uninstall`; `agent rules -file` twice; the hook
on a failed `curl`.

## 6. Alternatives considered

- **Leave `news.Config` where it is and pin the import list as found.** The test would then record
  that the server package links a fetcher, and the property would rest on nobody calling it.
- **Return the final URL in Block 1.** It reads as a keeper fact and is written by whoever answers
  the redirect.
- **Follow redirects off the host list and withhold the content.** The request to the unlisted
  host has then already been made, which is the thing the list exists to prevent.
- **Rewrite configuration files through a JSON encoder.** Reorders keys and reformats files that
  belong to other programs, and turns a one-line change into a diff of the whole file.
- **Use each vendor's command for every registration.** Three command-line interfaces whose flags
  change without notice, none of which has a dry run.
- **Keep fetched pages in memory.** A continued read would refetch, and a second agent on the same
  machine would fetch the same page again.
