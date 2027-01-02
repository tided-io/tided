# Quickstart

## Prerequisites

- Go 1.27+ (`CGO_ENABLED=0` static binary; no cgo required).
- Store location defaults to `$TIDED_HOME`, or `$HOME/Library/Application Support/tided` on macOS and `$XDG_DATA_HOME/tided` on Linux.

## 1. Build and verify

```sh
CGO_ENABLED=0 go build -o ./tided ./cmd/tided
sh hack/ci.sh
```

## 2. Sync a local folder module (`tided.toml`)

```sh
work=$(mktemp -d)
cp -R docs/decisions "$work/notes"
cat > "$work/tided.toml" <<'EOF'
[project]
name = "demo"

[[module]]
name = "decisions"
source = "./notes"
shape = "folder"
schedule = "10s"
EOF

(cd "$work" && TIDED_HOME="$work/store" "$OLDPWD/tided" sync -once)
(cd "$work" && TIDED_HOME="$work/store" "$OLDPWD/tided" status)
(cd "$work" && TIDED_HOME="$work/store" "$OLDPWD/tided" status -json)
(cd "$work" && TIDED_HOME="$work/store" "$OLDPWD/tided" read decisions -max-bytes 200)
```

`sync -once` fetches without starting a background daemon. Omit `-once` (or use `tided add <url>`) to start the background keeper daemon; TIDED prints the started daemon's PID and store path.

## 3. Monitor HTTP pages, structural components, packages, and redirects

Declare `shape = "page"` (HTML stripped to text), `shape = "pages"` (same-origin link-walk under a path prefix), `shape = "components"` (clean-room HTML5 structural extraction with selectable `parsers`), `shape = "raw"` (exact publisher bytes), `shape = "links"` (sorted resolved hyperlinks invariant to page chrome), `shape = "feed"`, `shape = "json"`, or `shape = "news"` in `tided.toml`. Add `capture = "package"` or `"screenshot"`, `render_wait`, `driver = "<slug>"`, and opt-in `tools = ["redirect_trace", "screenshot"]` per module.

See [examples/crawler-core-template/](../../examples/crawler-core-template/), [docs/user/extending.md](extending.md), [examples/us-federal-tax/tided.toml](../../examples/us-federal-tax/tided.toml), and [examples/news/tided.toml](../../examples/news/tided.toml).

## 4. Export deterministic policy features or run `tided parse` offline

- Parse saved HTML offline with zero daemon startup: `tided parse -url https://example.org/page page.html`
- Export deterministic JSONL feature rows (with JSON `null` for any disabled lens or tool): `tided features`
- Optionally run a `graphula/v1` policy graph through an operator-installed `graphula` binary: `tided gate -graph examples/policy-gate/escalation.graphula.json -output decision`

## 5. Serve bounded reads over MCP

Run `tided mcp` inside any directory containing a `tided.toml` (or pass `-project <name>`). MCP exposes:
- `resources/list` and `resources/read` for `tided://<project>/<module>/<path>`
- `tided_list` — modules with `source`, `fresh_as_of`, `changed_since`, `source_as_of`, `stale`, and `versions`
- `tided_read` — a bounded read in two blocks: an envelope carrying `sha256`, `source`, `content_type`, `binary`, `fresh_as_of`, `changed_since`, `source_as_of`, `stale`, `bytes`, `tokens_estimate`, and `truncated`, then the text between `<tided-data>` tags
- `tided_grep` — regex search enforcing the same per-harness daily token budget (R-15)
- `tided_versions`, `tided_diff` and `tided_removals` — the stored versions of a module, what changed between two of them, and what its source no longer holds

[Kept Sources](kept-sources.md) shows what else a module can be told and asked.
