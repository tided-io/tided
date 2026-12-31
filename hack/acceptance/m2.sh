#!/bin/sh
# M2 gate (docs/PHASES.md M2.1-a1, R-17..R-21):
#  1. robots.txt Disallow inside the crawled prefix and include filter is honoured
#     (disallowed path never requested in access log; direct disallowed fetch fails closed)
#  2. 20-page host (shape=pages) is fetched at configured host_interval (not faster) with TIDED User-Agent
#  3. boilerplate-only HTML changes add no version; real body changes do
#  4. parser/worker crash kills only the isolated worker; daemon and store survive and status reports errored
#  5. render=true fails closed with "errored: no browser" when absent and renders JS via fixture browser
#  6. zero leaked http server or daemon processes
#  7. the daemon `tided add` starts carries -stop-without-store and stops when its store is removed,
#     or emptied around what a pass wrote; a daemon with that flag does not start without a store
#     and makes none; one without the flag keeps running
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
  if [ -n "${apid:-}" ]; then
    # Started by `tided add`, so it is no child of this shell: there is nothing to wait for.
    kill "$apid" 2>/dev/null || true
    apid=""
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

cat > "$work/fake-chrome.sh" <<EOF
#!/bin/sh
FAKE_CHROME_HTML='<html><body><main><h1>JS_RENDERED_BY_M2</h1></main></body></html>' exec python3 "$PWD/hack/acceptance/fake_chrome.py" "\$@"
EOF
chmod +x "$work/fake-chrome.sh"
TIDED_BROWSER="$work/fake-chrome.sh" "$T" fetch -project m2gate -force >/dev/null 2>&1
"$T" read rendered -project m2gate | grep -q "JS_RENDERED_BY_M2" || { echo "M2: fixture browser render failed"; exit 1; }
echo "[m2] render tier verified"

# The stand-in shows what TIDED asks of a browser. What the page then does only a browser can show.
cat > "$work/site/again.html" <<'EOF'
<!doctype html><title>Again</title><h1>Harbour notes</h1><p>The ferry leaves the north pier at nine.</p>
<script>setTimeout(function () { location.reload() }, 100)</script>
EOF
"$T" fetch "http://127.0.0.1:${port}/again.html" -driver chrome -json > "$work/again.json" 2>/dev/null || true
python3 - "$work/again.json" "$work/access.jsonl" <<'PY'
import base64, json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    got = json.load(f)
if got.get("reason") == "no_browser":
    print("[m2] a page that loads itself again: not run, no browser is installed")
    sys.exit(0)
with open(sys.argv[2], encoding="utf-8") as f:
    asked = sum(json.loads(line)["path"] == "/again.html" for line in f)
text = b"".join(base64.b64decode(f["content"]) for f in got.get("files") or [])
assert got["outcome"] == "fetched" and b"nine" in text, got
assert asked == 2, f"a page that loads itself again was asked for {asked} times, want 2"
print("[m2] a page that loads itself again is asked for twice and read")
PY

echo "[m2] 5. verify which daemon stops when its store is removed"
# The helpers below read their arguments from named variables, set on the line that calls them.
# exited waits up to wsecs seconds for process wpid to exit.
exited() {
  i=0
  while kill -0 "$wpid" 2>/dev/null && [ "$i" -lt "$wsecs" ]; do sleep 1; i=$((i + 1)); done
  ! kill -0 "$wpid" 2>/dev/null
}
# scratch_store makes a store at store_dir the way a person does, with `tided add`, and leaves in
# apid the daemon that command started.
scratch_store() {
  TIDED_HOME="$store_dir" "$T" add "http://127.0.0.1:${port}/article.html" -project m2stop -name article -schedule 1h -shape page >"$work/add-stop.out" 2>&1 || {
    echo "M2: tided add on a scratch store failed"; cat "$work/add-stop.out"; exit 1; }
  [ -f "$store_dir/daemon.pid" ] || { echo "M2: tided add left no daemon.pid"; cat "$work/add-stop.out"; exit 1; }
  apid="$(cat "$store_dir/daemon.pid")"
}
# remove_store removes the store at store_dir. The daemon `tided add` started may be writing its
# first pass at that moment, and what it writes keeps the directory from going. The removal is
# then tried again, after that pass.
remove_store() {
  i=0
  while ! rm -rf "$store_dir" 2>/dev/null; do
    i=$((i + 1))
    [ "$i" -lt 5 ] || { echo "M2: the scratch store $store_dir could not be removed"; exit 1; }
    sleep 1
  done
}
# flagged_daemon makes a store at store_dir and serves it with a daemon started by hand with the
# flag, left in dpid, so that what the daemon says is kept in said_in, outside the store. It
# returns after the daemon's first pass, the one pass that writes into a store with nothing due.
flagged_daemon() {
  scratch_store
  kill "$apid" 2>/dev/null || true
  wpid="$apid" wsecs=10 exited || { echo "M2: the daemon tided add started did not stop when signalled"; exit 1; }
  apid=""
  TIDED_HOME="$store_dir" "$T" daemon -tick 200ms -stop-without-store >"$said_in" 2>&1 &
  dpid=$!
  i=0
  while [ "$(cat "$store_dir/daemon.pid" 2>/dev/null || true)" != "$dpid" ] && [ "$i" -lt 10 ]; do sleep 1; i=$((i + 1)); done
  [ "$(cat "$store_dir/daemon.pid" 2>/dev/null || true)" = "$dpid" ] || { echo "M2: a daemon with -stop-without-store did not start on a scratch store"; cat "$said_in"; exit 1; }
  sleep 1
}
# stopped_saying waits for the daemon in dpid to stop and looks for saying in what it said.
stopped_saying() {
  if ! wpid="$dpid" wsecs=10 exited; then
    echo "M2: daemon kept running; expected it to stop saying: $saying"
    cat "$said_in"
    exit 1
  fi
  wait "$dpid" 2>/dev/null || true
  dpid=""
  grep -q "$saying" "$said_in" || { echo "M2: daemon stopped without saying: $saying"; cat "$said_in"; exit 1; }
}

# The case that leaked: a scratch store, `tided add`, then the store removed. Nobody supervises
# the daemon `tided add` starts, so it must carry the flag and stop on its own.
store_dir="$work/add-home"
scratch_store
ps -o args= -p "$apid" | grep -q -- '-stop-without-store' || {
  echo "M2: the daemon tided add started does not carry -stop-without-store"
  ps -o args= -p "$apid" || true
  exit 1
}
remove_store
wpid="$apid" wsecs=15 exited || { echo "M2: the daemon tided add started kept running after its store was removed"; exit 1; }
apid=""

# With the flag: stops within a few ticks of its store being gone, says why, and puts nothing
# back. The store is moved away in one step, so the daemon cannot see it half removed: a removal
# takes the lock file before the directory, and a tick between the two gives the other reason.
store_dir="$work/gone-home" said_in="$work/gone-daemon.log"
flagged_daemon
mv "$store_dir" "$store_dir.moved"
saying="was removed or replaced; stopping"
stopped_saying
[ ! -e "$store_dir" ] || { echo "M2: the stopped daemon put its store path back"; exit 1; }

# A removal that runs into a pass cannot finish: the directory stays, holding what the pass
# wrote, without the lock file the starting command left. The daemon stops all the same.
store_dir="$work/left-home" said_in="$work/left-daemon.log"
flagged_daemon
rm -f "$store_dir/daemon.lock"
saying="no longer holds the daemon.lock this daemon started with; stopping"
stopped_saying

# What is left there is not a store: a daemon with the flag does not start on it.
said_in="$work/left-again.log"
TIDED_HOME="$store_dir" "$T" daemon -tick 200ms -stop-without-store >"$said_in" 2>&1 &
dpid=$!
saying="is gone (.*daemon.lock.*); not starting"
stopped_saying
[ ! -e "$store_dir/daemon.lock" ] || { echo "M2: a daemon told to stop without its store made the lock file"; exit 1; }

# With the flag and no store: does not start and does not make one.
store_dir="$work/never-home" said_in="$work/never-daemon.log"
TIDED_HOME="$store_dir" "$T" daemon -tick 200ms -stop-without-store >"$said_in" 2>&1 &
dpid=$!
saying="is gone (.*); not starting"
stopped_saying
[ ! -e "$store_dir" ] || { echo "M2: a daemon told to stop without its store made the store"; exit 1; }

# Without the flag (a daemon someone registered or started by hand): keeps running.
kept_home="$work/kept-home"
TIDED_HOME="$kept_home" "$T" daemon -tick 200ms >"$work/kept-daemon.log" 2>&1 &
dpid=$!
i=0
while [ ! -f "$kept_home/daemon.pid" ] && [ "$i" -lt 10 ]; do sleep 1; i=$((i + 1)); done
[ -f "$kept_home/daemon.pid" ] || { echo "M2: daemon without the flag did not start"; cat "$work/kept-daemon.log"; exit 1; }
rm -rf "$kept_home" 2>/dev/null || { sleep 1; rm -rf "$kept_home" 2>/dev/null || true; }
sleep 2
kill -0 "$dpid" 2>/dev/null || { echo "M2: a daemon without -stop-without-store stopped when its store was removed"; cat "$work/kept-daemon.log"; exit 1; }
kill "$dpid" 2>/dev/null || true
wait "$dpid" 2>/dev/null || true
dpid=""
echo "[m2] daemon stop on a removed store verified"

echo "M2: met"
