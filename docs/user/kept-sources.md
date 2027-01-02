# Kept Sources

A kept source is a `[[module]]` in `tided.toml` that TIDED fetches on its schedule. This page covers
what a source can be told beyond its address, its shape and its schedule, and what can be asked of it
later. The basics are in [Core Concepts](concepts.md). Run `tided sync` after every change of
`tided.toml`.

## Three times

| Field | What it says | When it moves |
|---|---|---|
| `fresh_as_of` | when TIDED last checked the source and got an answer | with every check that succeeds |
| `changed_since` | when TIDED last stored content that differs from the version before it | with every stored change |
| `source_as_of` | the date the source gives its content | when the source gives another one |

A page that was checked a minute ago can carry a report from last spring: `fresh_as_of` is then a
minute old and `source_as_of` is from last spring.

`source_as_of_basis` says where that date comes from:

| Basis | The date is |
|---|---|
| `last-modified` | the `Last-Modified` header the page or file was sent with |
| `item-max` | that of the newest entry of a feed |
| `feed-updated` | the feed's own, when none of its entries has one |
| `reader-meta` | the one an external reader found in the file, such as the last change of a Word document |

It is the word of the source, and TIDED does not check it. Both fields are left out when the source
gives no date, and when the date cannot be that of the content: one ahead of the answer, one from
before 1990, or the moment of the answer itself, which many servers send for every page they build.
Sources of more than one page (`shape = "pages"`, `"folder"`, `"news"`) and pages read in a browser
have none yet.

`tided read`, `tided fetch <url> -json`, `tided status -json` and `tided versions -json` show the date,
and so do `tided_read`, `tided_list`, `tided_grep`, `tided_versions` and `tided_fetch` over MCP. A
stored version keeps the one it was captured with.

## A source that publishes at set times

```toml
[project]
name = "office"

[[module]]
name = "rates"
source = "https://example.org/rates"
shape = "page"
schedule = "15m"

[module.freshness]
timezone = "Europe/Berlin"
days = ["mon", "tue", "wed", "thu", "fri"]
hours = ["07:00-19:00"]
closed = ["2027-04-05", "2027-12-27"]
fresh_for = "4h"
hold_for = "72h"
```

The source is asked while it is open, and left alone outside these hours. At any hour it is asked for
the first time, after `tided invalidate rates`, when `tided corridor check` finds that it has changed,
and by `tided fetch -force`, which asks every source of the project. Hours in which it is closed do not
count as age, so what was read late on Friday is as fresh on Monday morning.

A read says how the content stands in `freshness_tier`: `fresh`, then `stale_held` once it is older
than `fresh_for`, then `missing` once it is older than `hold_for`. The text comes with all three, also
with `missing`, and `stale` is true for the last two.

| Key | Meaning | When left out |
|---|---|---|
| `timezone`, `days`, `hours`, `closed` | when the source can publish. `hours` takes several ranges, `closed` takes dates | always open, in UTC |
| `preset` | `us-business` (Monday to Friday, 09:00 to 17:00 in New York) or `us-market` (09:30 to 16:00) | none |
| `fresh_for` | how long content is `fresh` after the last check that succeeded, in open hours | the schedule |
| `hold_for` | the age at which it is `missing`, in open hours too. Between the two it is `stale_held` | `fresh_for` |
| `background_refresh` | how often the source is asked while it is closed | not at all |
| `expected_cadence`, `silence_factor` | how often the content changes, and how many times that long it may stay the same. With `expected_cadence = "24h"` and the factor 2 a source that answers and has not changed for 48 open hours reads `silent: true` | off, factor 2 |
| `hold_on_transient_error` | with `true`, a failed check leaves content `stale_held` until it is older than `hold_for` | a failed check makes it `missing` |

Durations are written in hours, minutes and seconds (`72h`, `90m`); there is no unit for days.
`allow_fallback_mirror` and `policy_graph` are accepted in this table and do nothing yet.

## CSV, JSON and documents

A reader turns a file into text before it is stored. What it leaves out can change as often as it
likes without making a new version.

```toml
[[module]]
name = "series"
source = "https://example.org/data/series.csv"
shape = "raw"
schedule = "6h"
reader = "csv"

[module.reader_options]
columns = ["date", "region", "value"]
sort_by = "date"

[[module]]
name = "service"
source = "https://example.org/api/status.json"
shape = "raw"
schedule = "10m"
reader = "json-select"

[module.reader_options]
select = ["updated", "incidents[].id", "incidents[].title"]
```

| Reader | `reader_options` |
|---|---|
| `csv` | `columns` (names, or positions counted from 0), `sort_by` (one column, compared as text), `delimiter` (one character), `max_rows` |
| `json-select` | `select` (names joined by dots, with `[]` after the name of a list) |

A column the table does not have fails the fetch, and the version stored before stays. A path the JSON
does not have is stored as `null`. A table with more than `max_rows` rows, 10,000 unless it is set, is
cut there, and a read does not say so: set it above the size of the table.

`keep_raw = true` stores the file as it came beside the text, under the path `raw`. Every change of the
file then makes a version, also one the reader leaves out.

PDF, Word and Excel files are read by programs of their own, `reader = "pdf"`, `"docx"` and `"xlsx"`.
Build them with Go from [`tided-plugins`](https://github.com/tided-io/tided-plugins), into a folder of
your `PATH`:

```sh
git clone https://github.com/tided-io/tided-plugins
cd tided-plugins/readers/pdf
CGO_ENABLED=0 go build -o ~/.local/bin/tided-reader-pdf .
```

A reader can stand in any other folder too, when `TIDED_READER_PDF` and its like name the file.

`tided install` registers the background service that fetches on schedule. The service looks for readers
and browser drivers where the shell did that ran `tided install`. Run that once more when one of them
comes to another folder. It writes the `PATH` anew, with what your shell has set of the variables that
name a browser, a driver or a reader. Every other variable in the service file stays as it is.

## What changed, what went, what it said before

```sh
tided versions rates                            # the stored versions, newest first
tided diff rates                                # the last change, line by line
tided diff rates 1 3                            # from version 1 to version 3
tided removals series                           # the rows a table no longer holds
tided read rates -version 2                     # the text of version 2
tided read rates -as-of 2027-01-04T09:00:00Z    # the text that was stored at that moment
```

An agent has the same in `tided_versions`, `tided_diff`, `tided_removals`, and in `version` and `as_of`
of `tided_read`. TIDED keeps 50 versions of a source, or as many as `keep_versions` says in its
`[[module]]`. `tided removals` works for feeds and for lists of links too, and for the parts of a JSON
file. It goes back further, over the newest 2,000. A removal says what went and when TIDED noticed. It
does not say why: an entry that aged out of a feed and one that was taken down look alike.
With `shape = "pages"` a page that fails in one check counts as gone too. It is missing from that
version, and back in the next one once it answers.

## What an agent gets

Over MCP the text of a source comes in two blocks. The first is JSON written by TIDED: the source, its
digest, its times. The second is the text of the source between `<tided-data id="...">` tags, whose id is random
for each answer, so a page cannot close the tag and go on in TIDED's voice. Text that imitates the tag
is escaped, and the first block counts how often (`neutralized`). This helps a model to tell data from
instructions. It does not force it to. `tided_fetch` adds a third block, framed like the second, for the
addresses a site named: the one it led to, and the feeds and site maps found when the page could not be
read. `tided_list` and `tided_versions` return no text of a source and have no frame.

`tided mcp -framing none`, or `framing = "none"` in a call, takes the frame away: `tided_read`,
`tided_diff` and `tided_removals` answer with one JSON object, `tided_grep` with its lines. `tided_fetch`
keeps the frame. `tided read` prints the JSON object too, and with `-framing delimited` the two blocks.

`exposure = "structured"` on a module keeps what is stored under `raw` from the agents. They see the
chosen columns or fields, and not the file these come from. `tided_versions` still lists the name.
