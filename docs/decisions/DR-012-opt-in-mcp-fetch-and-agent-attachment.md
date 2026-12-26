# DR-012: Opt-in MCP fetch tool and agent attachment

**Date:** 2026-12-25. **Status:** decided. **Maintainer:** veronaimars.

## Question

How does an agent learn that TIDED is the way to read a web page, and may the MCP server fetch a
page on the agent's behalf?

## Context

Verified 2026-12-25 by reading the code:

1. `tided mcp` serves six tools over the store (`tided_list`, `tided_read`, `tided_versions`,
   `tided_diff`, `tided_removals`, `tided_grep`). It sends no server `instructions`, and its tool
   descriptions state mechanics, not when to call the tool (`internal/mcpserver/server.go`).
2. [DR-008](DR-008-untrusted-content-mcp-envelope.md) Layer 3 keeps the server read-only at compile
   time: `internal/mcpserver` imports `budget`, `envelope` and `store`. No test holds that line, and
   the packages those three reach include `internal/news` and `internal/netguard`, which import
   `net/http` and `os/exec`: the store's module type carries the news limits, so the news fetcher
   is linked into the server package although the server calls none of it
   (`go list -deps ./internal/mcpserver`).
3. M2.10 gave `tided fetch <url> -auto -json` a typed answer (`outcome`, `reason`, `next`), but
   nothing in an agent's context says the command exists. An agent that needs a page reaches for
   `curl`, receives a `403` or a script shell, and stops.
4. A model driven by a tool loop has no shell. With a read-only server it can read what an operator
   kept and nothing else.
5. The project a server serves is the one named by the `tided.toml` found from the working
   directory upward, else the directory's name (`cmd/tided/main.go`, `projectDefault`). An agent
   harness starts the server wherever it happens to be, so outside a project the server lists
   nothing.

## Decision

1. **The default server stays read-only, and a test holds the line.** The news limits move to a
   leaf package, so the store no longer reaches the news fetcher. `internal/mcpserver` imports
   `budget`, `envelope` and `store` from this module and nothing else, and no package of this
   module that it reaches imports `net`, `net/http` or `os/exec`. A test in the package reads the
   import graph and fails when either statement stops being true. The MCP SDK the server is built
   on imports `net/http` for transports the server does not start; the server speaks stdio.
2. **`tided mcp -fetch` is the operator's opt-in.** It adds exactly one tool, `tided_fetch`. The
   handler is a function in the command package, handed to the server when it starts; the server
   package gains no import. A server started without the flag has no code path to the network.
3. **`tided_fetch` is bounded.** One absolute `http` or `https` URL under the web address rule
   (R-63), at most 2048 bytes. `GET` only. The caller chooses nothing else: no headers, no body,
   no driver, no render setting. The fetch is the `-auto` flow of M2.10, so it runs in the isolated
   workers, behind the `robots.txt` gate and per-origin pacing of
   [DR-011](DR-011-keeper-driver-gate-and-robots-opt-out.md), under `bytes_per_fetch`, with at most
   one browser fetch and one probe. A per-harness daily ceiling counts the fetches
   (`-fetch-per-day`), and calls to one origin are spaced inside the server. The answer uses the
   DR-008 delimited framing: keeper facts in the first block, everything that came from the page
   or its server inside a fence.
4. **An operator host list contains the tool.** With `-fetch-allow LIST` the tool requests a URL
   only when its host is on the list, and the worker refuses a redirect that leaves the list, so
   an open redirect on a listed host leads nowhere. A browser follows redirects and loads
   sub-resources on its own, and a probe reads more than the one URL, so with a list the tool
   makes the built-in HTTP fetch and nothing else.
5. **The fetch tool is an outbound channel, and the documents say so.** With `-fetch`, text a
   model has read can leave the machine inside a URL the model composes. The read-only default has
   no such channel. `-fetch-allow` bounds where a request can go and the daily ceiling bounds how
   many are made; nothing in TIDED can tell a URL the user wanted from one a page asked for. The
   flag suits a harness whose model already has network access, and a tool-only model when the
   operator accepts the channel or pairs the flag with `-fetch-allow`.
6. **Fetched pages are kept in a scratch project.** `tided_fetch` stores a page it read in the
   per-user project `tided-scratch`. The scheduler never refreshes that project. A repeat call
   inside `-fetch-ttl` is answered from the store, a call that continues a long page reads the
   stored copy, and the project keeps at most `-fetch-keep` pages, removing the least recently
   fetched.
7. **A server can be given a default project.** `tided mcp -default-project P` serves `P` when no
   `tided.toml` is found from the working directory upward, so one registration works from any
   directory. A manifest that is found still wins, and `-project` still forces one.
8. **Agents are told when to use TIDED, in five places.** The server sends `instructions`. Each
   tool description says when to call the tool. A second portable skill, `tided-fetch`, covers
   reading a page and what to do after a blocked `curl`. `tided agent rules` prints a short block
   for `AGENTS.md`, `CLAUDE.md` and `GEMINI.md`. An optional Claude Code hook, `tided agent hook`,
   adds one line of context after a failed `curl` or `wget`. All of this text routes by saying
   what to do.
9. **`tided agent install` writes only what it shows.** It registers the server with Claude Code,
   Codex and Antigravity and installs the skills. It edits the file each harness documents for the
   purpose and changes only its own entry, leaving every other byte of the file as it was; where a
   harness keeps registrations in a file it rewrites itself, the installer runs that harness's own
   command. Every file write prints a diff and keeps a backup, `-dry-run` writes nothing, a second
   run changes nothing, and `tided agent uninstall` removes what was installed.
10. **Politeness is unchanged.** `tided_fetch` cannot opt a host out of `robots.txt`, change the
   user agent or lift a ceiling. A refusal by the source is returned as a refusal.

## Consequences

- An agent that never read the documentation still learns the routing from the server it is
  attached to.
- A tool-only model can read a page nobody added, when its operator chose that.
- DR-008 Layer 3 now has two states. Default: no network path from the server, held by the import
  test. With `-fetch`: one tool, bounded as above, and the outbound channel stated in item 5.
- With `-fetch-allow`, a page that needs a browser is reported as such (`next` names the driver)
  and is read from a shell by whoever holds one.
- The scratch project is a cache, not a kept source: it has no schedule and no manifest, and
  `tided status` reports it only when asked for by name.
- `tided agent install` touches configuration that belongs to other programs. It therefore
  refuses a file it cannot parse, leaves an entry it did not write, and says which of the two
  happened.

## Alternatives considered

- **A fetch tool that is always on.** Changes the threat model of every existing installation
  without anyone choosing it.
- **The fetch tool inside `internal/mcpserver`.** Gives up the compile-time property for the
  default server as well.
- **Caller-chosen driver, render or header arguments.** Puts fetch policy in the hands of
  whichever model is driving.
- **A second server binary.** The same boundary as a flag, with two registrations per harness.
- **Instructions only in documentation.** Reaches a person who reads it, not an agent that
  attached five seconds ago.
