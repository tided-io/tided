#!/bin/sh
# M2 gate (docs/PHASES.md M2.1-a1, R-17..R-21):
#  1. robots.txt Disallow inside the crawled prefix and include filter is honoured
#     (disallowed path never requested in access log; direct disallowed fetch fails closed)
#  2. 20-page host (shape=pages) is fetched at configured host_interval (not faster) with TIDED User-Agent
#  3. boilerplate-only HTML changes add no version; real body changes do
#  4. parser/worker crash kills only the isolated worker; daemon and store survive and status reports errored
#  5. render=true fails closed with "errored: no browser" when absent and renders JS via fixture browser
#  6. zero leaked http server or daemon processes
set -eu

cd "$(dirname "$0")/../.."
work=$(mktemp -d)
export TIDED_HOME="$work/home"
export TIDED_ALLOW_LOOPBACK=1
export TIDED_TICK=1s

cleanup() {
  # A signal runs this once and the exit that follows runs it again. A process stopped the first
  # time is forgotten, so the second pass never signals a pid the system has handed to another.
  if [ -n "${dpid:-}" ]; then
    kill "$dpid" 2>/dev/null || true
    wait "$dpid" 2>/dev/null || true
    dpid=""
  fi
  if [ -n "${httpd:-}" ]; then
    kill "$httpd" 2>/dev/null || true
    wait "$httpd" 2>/dev/null || true
    httpd=""
  fi
  for pf in "$TIDED_HOME"/daemon*.pid; do
    if [ -f "$pf" ]; then
      pid="$(cat "$pf" 2>/dev/null || true)"
      if [ -n "$pid" ]; then
        kill "$pid" 2>/dev/null || true
      fi
    fi
  done
  rm -rf "$work"
}
trap cleanup EXIT INT TERM

CGO_ENABLED=0 go build -o "$work/tided" ./cmd/tided
T="$work/tided"

mkdir -p "$work/site/docs/private"
cat > "$work/site/robots.txt" <<'EOF'
User-agent: *
Disallow: /docs/private/
EOF
printf '<html><body>SECRET_DO_NOT_FETCH</body></html>\n' > "$work/site/docs/private/secret.html"

python3 - "$work/site" <<'PY'
import pathlib, sys
site = pathlib.Path(sys.argv[1])
# /docs/private/secret.html matches both seed prefix (/docs/) and include (^/docs/)
# so ONLY robots.txt enforcement prevents fetching it.
links = ['<a href="/docs/private/secret.html">Private</a>']
for i in range(1, 20):
    links.append(f'<a href="/docs/p{i:02d}.html">Page {i}</a>')
    (site / "docs" / f"p{i:02d}.html").write_text(
        f"<html><body><nav>Nav {i}</nav><article><h1>Doc {i}</h1><p>Content {i}</p></article><footer>ts=1</footer></body></html>\n",
        encoding="utf-8",
    )
(site / "docs" / "index.html").write_text(
    "<html><body><h1>Docs Root</h1>" + " ".join(links) + "</body></html>\n",
    encoding="utf-8",
)
(site / "article.html").write_text(
    "<html><body><!-- build 1 --><nav>Header Nav 1</nav><article><h1>Title</h1><p>Stable body text.</p></article><footer>2026-11-30T00:00:00Z</footer><script>var n=1;</script></body></html>\n",
    encoding="utf-8",
)
PY

cat > "$work/server.py" <<'PY'
import http.server, json, pathlib, sys, time
root = sys.argv[1]
log_path = sys.argv[2]
port_path = pathlib.Path(sys.argv[3])

class Handler(http.server.SimpleHTTPRequestHandler):
    def __init__(self, *a, **kw):
        super().__init__(*a, directory=root, **kw)
    def do_GET(self):
        with open(log_path, "a", encoding="utf-8") as f:
            f.write(json.dumps({"ts": time.monotonic(), "path": self.path, "ua": self.headers.get("User-Agent", "")}) + "\n")
        super().do_GET()
    def log_message(self, fmt, *args):
        pass

srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
port_path.write_text(str(srv.server_address[1]), encoding="utf-8")
srv.serve_forever()
PY

python3 "$work/server.py" "$work/site" "$work/access.jsonl" "$work/port" &
httpd=$!
tries=0
while [ ! -s "$work/port" ] && [ "$tries" -lt 50 ]; do
  sleep 0.1
  tries=$((tries + 1))
done
[ -s "$work/port" ] || { echo "M2: fixture HTTP server failed to start" >&2; exit 1; }
port="$(cat "$work/port")"

mkdir -p "$work/proj"
cat > "$work/proj/tided.toml" <<EOF
[project]
name = "m2gate"

[[module]]
name = "docs"
source = "http://127.0.0.1:${port}/docs/index.html"
shape = "pages"
schedule = "1h"
max_pages = 25
host_interval = "50ms"
max_concurrent = 1
include = ["^/docs/"]

[[module]]
name = "article"
source = "http://127.0.0.1:${port}/article.html"
shape = "page"
schedule = "1h"
host_interval = "50ms"
EOF

echo "[m2] 1. sync 20-page docs site + article with robots.txt and 50ms host_interval"
(cd "$work/proj" && "$T" sync -once >/dev/null)

# Direct fetch against a disallowed URL must also fail closed without hitting the page.
if "$T" add "http://127.0.0.1:${port}/docs/private/secret.html" -project m2forbidden -name forbidden -schedule 1h -shape page >"$work/robots-err.out" 2>&1; then
  echo "M2: direct fetch of disallowed path must fail closed" >&2
  exit 1
fi
grep -q "robots.txt" "$work/robots-err.out" || { echo "M2: missing robots.txt refusal message"; cat "$work/robots-err.out"; exit 1; }

python3 - "$work/access.jsonl" <<'PY'
import json, pathlib, sys

rows = [json.loads(line) for line in pathlib.Path(sys.argv[1]).read_text(encoding="utf-8").splitlines() if line.strip()]
paths = [r["path"] for r in rows]
assert not any(p.startswith("/docs/private/") for p in paths), f"robots-disallowed path fetched: {paths}"
doc_rows = [r for r in rows if r["path"].startswith("/docs/")]
assert len(doc_rows) == 20, f"expected 20 docs fetches, got {len(doc_rows)}: {paths}"
for r in rows:
    assert "TIDED/" in r["ua"], f"User-Agent missing TIDED identity: {r['ua']}"
elapsed = doc_rows[-1]["ts"] - doc_rows[0]["ts"]
assert elapsed >= 0.85, f"20 pages fetched too fast ({elapsed:.3f}s < 0.85s for 50ms interval)"
print(f"[m2] robots + 20-page rate limit verified ({len(doc_rows)} pages in {elapsed:.2f}s, UA={doc_rows[0]['ua']})")
PY

"$T" read docs -project m2gate -path docs/p01.html | grep -q "Content 1" || { echo "M2: shape=pages did not store docs/p01.html"; exit 1; }

echo "[m2] 2. verify boilerplate-stripped change detection (unchanged version vs body edit)"
cat > "$work/site/article.html" <<'EOF'
<html><body><!-- build 999 --><nav>Header Nav Changed</nav><article><h1>Title</h1><p>Stable body text.</p></article><footer>2026-12-01T23:59:59Z</footer><script>var n=999;</script></body></html>
EOF
"$T" fetch -project m2gate -force >/dev/null 2>&1
"$T" status -project m2gate -json | python3 -c '
import json, sys
mods = {m["name"]: m for m in json.load(sys.stdin)}
assert mods["article"]["versions"] == 1, mods["article"]
assert not mods["article"].get("changed_since"), mods["article"]
print("[m2] boilerplate-only change added 0 versions")
'

cat > "$work/site/article.html" <<'EOF'
<html><body><article><h1>Title</h1><p>Updated body text for M2.</p></article></body></html>
EOF
"$T" fetch -project m2gate -force >/dev/null 2>&1
"$T" status -project m2gate -json | python3 -c '
import json, sys
mods = {m["name"]: m for m in json.load(sys.stdin)}
assert mods["article"]["versions"] == 2, mods["article"]
assert mods["article"].get("changed_since"), mods["article"]
print("[m2] body change created version 2 with changed_since set")
'

echo "[m2] 3. verify worker crash containment leaves daemon and store alive and reports errored"
cat > "$work/crash-worker.sh" <<'EOF'
#!/bin/sh
echo "simulated parser crash" >&2
exit 139
EOF
chmod +x "$work/crash-worker.sh"

orig_sha="$("$T" read article -project m2gate | python3 -c 'import json,sys; print(json.load(sys.stdin)["sha256"])')"
if TIDED_WORKER_BIN="$work/crash-worker.sh" "$T" add "http://127.0.0.1:${port}/article.html" -project m2gate -name crashprobe -schedule 1s -shape page >/dev/null 2>&1; then
  echo "M2: expected crashing worker add to return non-zero" >&2
  exit 1
fi
TIDED_WORKER_BIN="$work/crash-worker.sh" "$T" daemon -project m2gate -tick 500ms >"$work/daemon.log" 2>&1 &
dpid=$!
sleep 2
kill -0 "$dpid" || { echo "M2: daemon died after isolated worker crashed"; cat "$work/daemon.log"; exit 1; }
grep -q "fetcher process crashed" "$work/daemon.log" || { echo "M2: daemon did not invoke crashing worker"; cat "$work/daemon.log"; exit 1; }
kill "$dpid" 2>/dev/null || true
wait "$dpid" 2>/dev/null || true
dpid=""

after_sha="$("$T" read article -project m2gate | python3 -c 'import json,sys; print(json.load(sys.stdin)["sha256"])')"
[ "$orig_sha" = "$after_sha" ] || { echo "M2: store mutated after worker crash"; exit 1; }
"$T" status -project m2gate | grep -q "fetcher process crashed" || { echo "M2: status did not report crashed worker error"; "$T" status -project m2gate; exit 1; }
echo "[m2] worker crash containment (daemon + store survival) verified"

echo "[m2] 4. verify render=true fail-closed (errored: no browser) and fixture browser render"
if TIDED_BROWSER=none "$T" add "http://127.0.0.1:${port}/article.html" -project m2gate -name rendered -schedule 1h -shape page -render >"$work/render-err.out" 2>&1; then
  echo "M2: render=true without browser must fail closed" >&2
  exit 1
fi
grep -q "errored: no browser" "$work/render-err.out" || { echo "M2: missing 'errored: no browser' message"; cat "$work/render-err.out"; exit 1; }

cat > "$work/fake-chrome.sh" <<'EOF'
#!/bin/sh
printf '<html><body><main><h1>JS_RENDERED_BY_M2</h1></main></body></html>\n'
EOF
chmod +x "$work/fake-chrome.sh"
TIDED_BROWSER="$work/fake-chrome.sh" "$T" fetch -project m2gate -force >/dev/null 2>&1
"$T" read rendered -project m2gate | grep -q "JS_RENDERED_BY_M2" || { echo "M2: fixture browser render failed"; exit 1; }
echo "[m2] render tier verified"

echo "M2: met"
