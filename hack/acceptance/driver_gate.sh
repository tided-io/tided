#!/bin/sh
# Offline loopback acceptance proof for the keeper-side driver gate and operator robots opt-out
# (DR-011, docs/design/driver-gate-and-robots-opt-out.md):
#   1. robots.txt enforced: an external driver is never started for a disallowed source, is started
#      once for an allowed one, and the built-in HTTP path refuses the same disallowed path.
#   2. TIDED_ROBOTS_OPT_OUT=<host>: both drivers fetch the disallowed path, no robots.txt request is
#      made for the opted-out fetches, and state, status (table and JSON) and the read envelope
#      carry robots_policy = operator_opt_out. A module on an allowed path stays unmarked only when
#      robots.txt was enforced for it.
#   3. An invalid opt-out value fails closed: nothing is fetched and the error names the entry.
#   4. No manifest key can enable the opt-out: a manifest carrying one is refused by name.
#   5. A source the keeper cannot parse (embedded credentials, a bad escape) never reaches a driver,
#      and a module or manifest naming one is refused.
#   6. One path has one verdict however it is spelled: dot segments and escaped letters are checked,
#      and requested, as the path a server would route, for the built-in fetch and for a driver.
#   7. A worker put in place of the built-in one through TIDED_WORKER_BIN is gated by the keeper.
#   8. Each stored version carries the policy it was fetched under: a versioned read, the versions
#      list, the diff and grep report it per version.
set -eu
cd "$(dirname "$0")/../.."
export TIDED_ALLOW_LOOPBACK=1

if [ "${TIDED_CI_SKIP_LOOPBACK:-0}" = "1" ]; then
  echo "driver_gate: skipped under TIDED_CI_SKIP_LOOPBACK=1 (requires loopback HTTP)"
  exit 0
fi

work=$(mktemp -d)
export TIDED_HOME="$work/home"
cleanup() {
  if [ -n "${httpd:-}" ]; then
    kill "$httpd" 2>/dev/null || true
    wait "$httpd" 2>/dev/null || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT

CGO_ENABLED=0 go build -o "$work/tided" ./cmd/tided
T="$work/tided"

# Fixture external driver: records every source it is started for, returns one text file.
cat > "$work/fake-driver.sh" <<EOF
#!/bin/sh
set -eu
exec python3 -c '
import base64, json, sys
req = json.loads(sys.stdin.read())
with open("$work/driver-starts.log", "a", encoding="utf-8") as f:
    f.write(req.get("source", "") + "\n")
body = ("driver body for " + req.get("source", "")).encode("utf-8")
print(json.dumps({
    "files": [{"path": "index", "content": base64.b64encode(body).decode("ascii"), "mime_type": "text/plain"}],
    "final_url": req.get("source"),
    "content_type": "text/plain",
    "raw_bytes": len(body),
}))
'
EOF
chmod +x "$work/fake-driver.sh"
: > "$work/driver-starts.log"

# Loopback site: robots.txt disallows /private/; every request path is logged.
python3 - "$work" <<'PY' &
import http.server, os, sys

work = sys.argv[1]
log_path = os.path.join(work, "requests.log")

class Handler(http.server.BaseHTTPRequestHandler):
    ticks = 0
    def log_message(self, fmt, *args):
        pass
    def do_GET(self):
        with open(log_path, "a", encoding="utf-8") as f:
            f.write(self.path + "\n")
        if self.path == "/robots.txt":
            b = b"User-agent: *\nDisallow: /private/\n"
            ct = "text/plain"
        elif self.path == "/open/tick":
            # A page whose text changes on every request, so every fetch stores a new version.
            Handler.ticks += 1
            b = ("<!doctype html><html><head><title>Tick</title></head><body><main><h1>Tick</h1>"
                 "<p>Body text for tick number %d, long enough to be kept as page content.</p></main></body></html>" % Handler.ticks).encode("utf-8")
            ct = "text/html; charset=utf-8"
        else:
            b = ("<!doctype html><html><head><title>Fixture</title></head><body><main><h1>Fixture</h1>"
                 "<p>Body text for " + self.path + " long enough to be kept as page content.</p></main></body></html>").encode("utf-8")
            ct = "text/html; charset=utf-8"
        self.send_response(200)
        self.send_header("Content-Type", ct)
        self.send_header("Content-Length", str(len(b)))
        self.end_headers()
        self.wfile.write(b)

srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
with open(os.path.join(work, "port"), "w", encoding="utf-8") as f:
    f.write(str(srv.server_address[1]))
srv.serve_forever()
PY
httpd=$!

i=0
while [ ! -s "$work/port" ]; do
  i=$((i + 1))
  [ "$i" -lt 100 ] || { echo "FAIL: httpd did not start" >&2; exit 1; }
  sleep 0.05
done
port=$(cat "$work/port")
: > "$work/requests.log"

mkdir -p "$work/proj"
cat > "$work/proj/tided.toml" <<EOF
[project]
name = "driver-gate"

[[module]]
name = "open-ext"
source = "http://127.0.0.1:$port/open/a"
schedule = "1h"
driver = "custom"
host_interval = "5ms"

[[module]]
name = "private-ext"
source = "http://127.0.0.1:$port/private/a"
schedule = "1h"
driver = "custom"
host_interval = "5ms"

[[module]]
name = "private-http"
source = "http://127.0.0.1:$port/private/b"
schedule = "1h"
host_interval = "5ms"

[[module]]
name = "tick"
source = "http://127.0.0.1:$port/open/tick"
schedule = "1h"
host_interval = "5ms"
EOF

sync_once() {
  (cd "$work/proj" && TIDED_DRIVER_CUSTOM="$work/fake-driver.sh" "$T" sync -once >"$work/sync.out" 2>&1)
}

# 1. Enforced: the sweep reports failure because two modules are disallowed.
if sync_once; then
  echo "FAIL: sync should report failure while robots.txt disallows two modules" >&2
  exit 1
fi
"$T" status -project driver-gate -json > "$work/status_enforced.json"
python3 - "$work/status_enforced.json" "$work/driver-starts.log" "$port" <<'PY'
import json, sys
st = {m["name"]: m for m in json.load(open(sys.argv[1], encoding="utf-8"))}
starts = [l for l in open(sys.argv[2], encoding="utf-8").read().split("\n") if l]
base = "http://127.0.0.1:" + sys.argv[3]
assert st["open-ext"]["versions"] == 1 and st["open-ext"]["stale"] is False, st["open-ext"]
assert "robots_policy" not in st["open-ext"], st["open-ext"]
for name in ("private-ext", "private-http"):
    assert st[name]["versions"] == 0 and st[name]["stale"] is True, st[name]
    assert any("disallowed by robots.txt" in e for e in st[name]["errors"]), st[name]
    assert "robots_policy" not in st[name], st[name]
assert starts == [base + "/open/a"], "driver must start only for the allowed source: %r" % starts
PY

# 2. Operator opt-out for the loopback host: no robots.txt request, content stored and marked.
: > "$work/requests.log"
: > "$work/driver-starts.log"
(cd "$work/proj" && TIDED_ROBOTS_OPT_OUT="127.0.0.1" TIDED_DRIVER_CUSTOM="$work/fake-driver.sh" "$T" sync -once >"$work/sync.out" 2>&1) || {
  echo "FAIL: opted-out sync failed" >&2; cat "$work/sync.out" >&2; exit 1; }
"$T" status -project driver-gate -json > "$work/status_optout.json"
"$T" status -project driver-gate > "$work/status_optout.txt"
"$T" read private-ext -project driver-gate > "$work/read_ext.json"
"$T" read private-http -project driver-gate > "$work/read_http.json"
python3 - "$work/status_optout.json" "$work/status_optout.txt" "$work/read_ext.json" "$work/read_http.json" "$work/requests.log" "$work/driver-starts.log" "$port" <<'PY'
import json, sys
st = {m["name"]: m for m in json.load(open(sys.argv[1], encoding="utf-8"))}
table = open(sys.argv[2], encoding="utf-8").read()
ext = json.load(open(sys.argv[3], encoding="utf-8"))
web = json.load(open(sys.argv[4], encoding="utf-8"))
reqs = [l for l in open(sys.argv[5], encoding="utf-8").read().split("\n") if l]
starts = sorted(l for l in open(sys.argv[6], encoding="utf-8").read().split("\n") if l)
base = "http://127.0.0.1:" + sys.argv[7]
for name in ("private-ext", "private-http"):
    assert st[name]["versions"] == 1 and st[name]["stale"] is False, st[name]
    assert st[name]["robots_policy"] == "operator_opt_out", st[name]
assert ext["robots_policy"] == "operator_opt_out" and "driver body for" in ext["content"], ext
assert web["robots_policy"] == "operator_opt_out" and "/private/b" in web["content"], web
assert table.count("[robots:opt-out]") >= 2, table
assert "/robots.txt" not in reqs, "opted-out fetches must not request robots.txt: %r" % reqs
assert "/private/b" in reqs, reqs
assert starts == [base + "/private/a"], starts
PY

# 3. An invalid value fails closed for every driver and names the entry.
: > "$work/requests.log"
: > "$work/driver-starts.log"
if (cd "$work/proj" && TIDED_ROBOTS_OPT_OUT="http://127.0.0.1" TIDED_DRIVER_CUSTOM="$work/fake-driver.sh" "$T" sync -once -force >"$work/sync.out" 2>&1); then
  echo "FAIL: sync must fail closed on an invalid TIDED_ROBOTS_OPT_OUT value" >&2
  exit 1
fi
grep -q 'TIDED_ROBOTS_OPT_OUT: invalid entry' "$work/sync.out" || {
  echo "FAIL: invalid opt-out error does not name the entry" >&2; cat "$work/sync.out" >&2; exit 1; }
[ ! -s "$work/requests.log" ] || { echo "FAIL: requests were made under an invalid opt-out value" >&2; cat "$work/requests.log" >&2; exit 1; }
[ ! -s "$work/driver-starts.log" ] || { echo "FAIL: driver started under an invalid opt-out value" >&2; exit 1; }

# 4. No manifest key enables the opt-out: the manifest is refused by name, and with the key
#    removed robots.txt is enforced again while content stored under the opt-out keeps its mark.
cp "$work/proj/tided.toml" "$work/proj/tided.toml.good"
cat >> "$work/proj/tided.toml" <<EOF

[[module]]
name = "private-key"
source = "http://127.0.0.1:$port/private/c"
schedule = "1h"
host_interval = "5ms"
robots = "ignore"
EOF
if (cd "$work/proj" && TIDED_DRIVER_CUSTOM="$work/fake-driver.sh" "$T" sync -once -force >"$work/sync.out" 2>&1); then
  echo "FAIL: a manifest carrying a robots key must be refused" >&2
  exit 1
fi
grep -q 'unknown manifest option module.robots' "$work/sync.out" || {
  echo "FAIL: manifest robots key was not refused by name" >&2; cat "$work/sync.out" >&2; exit 1; }
cp "$work/proj/tided.toml.good" "$work/proj/tided.toml"
if (cd "$work/proj" && TIDED_DRIVER_CUSTOM="$work/fake-driver.sh" "$T" sync -once -force >"$work/sync.out" 2>&1); then
  echo "FAIL: sync should report failure once robots.txt is enforced again" >&2
  exit 1
fi
"$T" status -project driver-gate -json > "$work/status_key.json"
python3 - "$work/status_key.json" <<'PY'
import json, sys
st = {m["name"]: m for m in json.load(open(sys.argv[1], encoding="utf-8"))}
assert "private-key" not in st, list(st)
for name in ("private-ext", "private-http"):
    assert st[name]["versions"] == 1 and st[name]["stale"] is True, st[name]
    assert any("disallowed by robots.txt" in e for e in st[name]["errors"]), st[name]
    assert st[name]["robots_policy"] == "operator_opt_out", st[name]
assert st["open-ext"]["stale"] is False and "robots_policy" not in st["open-ext"], st["open-ext"]
PY

# 5. A source the keeper cannot parse never reaches a driver, and no module can be kept for one.
: > "$work/requests.log"
: > "$work/driver-starts.log"
for bad in "http://user:pw@127.0.0.1:$port/private/x" "http://@127.0.0.1:$port/private/x" "http://127.0.0.1:$port/private/x#%zz"; do
  if TIDED_DRIVER_CUSTOM="$work/fake-driver.sh" "$T" fetch "$bad" -driver custom >"$work/fetch.out" 2>&1; then
    echo "FAIL: an external driver was started for the unparseable source $bad" >&2; exit 1
  fi
  grep -q 'reason=invalid_request' "$work/fetch.out" && grep -q 'external driver source refused' "$work/fetch.out" || {
    echo "FAIL: the unparseable source $bad was not refused by the gate" >&2; cat "$work/fetch.out" >&2; exit 1; }
  if "$T" add "$bad" -project driver-gate -name unparseable -schedule 1h >"$work/add.out" 2>&1; then
    echo "FAIL: a module was added for the unparseable source $bad" >&2; exit 1
  fi
  grep -q 'source:' "$work/add.out" || { echo "FAIL: add did not refuse the source $bad" >&2; cat "$work/add.out" >&2; exit 1; }
done
[ ! -s "$work/driver-starts.log" ] || { echo "FAIL: driver started for an unparseable source" >&2; cat "$work/driver-starts.log" >&2; exit 1; }
[ ! -s "$work/requests.log" ] || { echo "FAIL: requests were made for an unparseable source" >&2; cat "$work/requests.log" >&2; exit 1; }
mkdir -p "$work/badproj"
cat > "$work/badproj/tided.toml" <<EOF
[project]
name = "driver-gate-bad"

[[module]]
name = "creds"
source = "http://user:pw@127.0.0.1:$port/private/x"
schedule = "1h"
driver = "custom"
EOF
if (cd "$work/badproj" && TIDED_DRIVER_CUSTOM="$work/fake-driver.sh" "$T" sync -once >"$work/sync.out" 2>&1); then
  echo "FAIL: a manifest naming an unparseable source must be refused" >&2; exit 1
fi
grep -q 'needs an http(s) source' "$work/sync.out" || { echo "FAIL: manifest source was not refused" >&2; cat "$work/sync.out" >&2; exit 1; }

# 6. One path, one verdict: every spelling of a disallowed path is refused before any request for
#    it, and an allowed spelling is fetched as the normalised path.
: > "$work/requests.log"
: > "$work/driver-starts.log"
for spelled in "open/../private/x" "./private/x" "%70rivate/x" "open/%2e%2e/private/x" "/private/x" "open/..//private//x"; do
  if TIDED_DRIVER_CUSTOM="$work/fake-driver.sh" "$T" fetch "http://127.0.0.1:$port/$spelled" -driver custom >"$work/fetch.out" 2>&1; then
    echo "FAIL: an external driver fetched the disallowed path spelled $spelled" >&2; exit 1
  fi
  grep -q 'disallowed by robots.txt' "$work/fetch.out" || { echo "FAIL: driver fetch of $spelled was not a robots.txt refusal" >&2; cat "$work/fetch.out" >&2; exit 1; }
  if "$T" fetch "http://127.0.0.1:$port/$spelled" >"$work/fetch.out" 2>&1; then
    echo "FAIL: the built-in fetch read the disallowed path spelled $spelled" >&2; exit 1
  fi
  grep -q 'disallowed by robots.txt' "$work/fetch.out" || { echo "FAIL: built-in fetch of $spelled was not a robots.txt refusal" >&2; cat "$work/fetch.out" >&2; exit 1; }
done
[ ! -s "$work/driver-starts.log" ] || { echo "FAIL: driver started for a disallowed path" >&2; cat "$work/driver-starts.log" >&2; exit 1; }
if grep -q 'private' "$work/requests.log"; then
  echo "FAIL: a disallowed path was requested" >&2; cat "$work/requests.log" >&2; exit 1
fi
: > "$work/requests.log"
TIDED_DRIVER_CUSTOM="$work/fake-driver.sh" "$T" fetch "http://127.0.0.1:$port/private/../open/%7Ex" -driver custom >"$work/fetch.out" 2>&1 || {
  echo "FAIL: an allowed path spelled with dot segments was refused" >&2; cat "$work/fetch.out" >&2; exit 1; }
"$T" fetch "http://127.0.0.1:$port/private/../open/%7Ey" >"$work/fetch.out" 2>&1 || {
  echo "FAIL: the built-in fetch refused an allowed path spelled with dot segments" >&2; cat "$work/fetch.out" >&2; exit 1; }
python3 - "$work/driver-starts.log" "$work/requests.log" "$port" <<'PY'
import sys
starts = [l for l in open(sys.argv[1], encoding="utf-8").read().split("\n") if l]
reqs = [l for l in open(sys.argv[2], encoding="utf-8").read().split("\n") if l]
base = "http://127.0.0.1:" + sys.argv[3]
assert starts == [base + "/open/~x"], "the driver must be given the checked spelling: %r" % starts
assert "/open/~y" in reqs and not any("private" in r or ".." in r for r in reqs), reqs
PY

# 7. A worker put in place of the built-in one is gated by the keeper like an external driver.
: > "$work/requests.log"
: > "$work/driver-starts.log"
if TIDED_WORKER_BIN="$work/fake-driver.sh" "$T" fetch "http://127.0.0.1:$port/private/z" >"$work/fetch.out" 2>&1; then
  echo "FAIL: a replaced worker fetched a disallowed path" >&2; exit 1
fi
grep -q 'disallowed by robots.txt' "$work/fetch.out" || { echo "FAIL: replaced worker was not gated" >&2; cat "$work/fetch.out" >&2; exit 1; }
[ ! -s "$work/driver-starts.log" ] || { echo "FAIL: a replaced worker was started for a disallowed path" >&2; exit 1; }
TIDED_WORKER_BIN="$work/fake-driver.sh" "$T" fetch "http://127.0.0.1:$port/open/z" >"$work/fetch.out" 2>&1 || {
  echo "FAIL: a replaced worker was refused an allowed path" >&2; cat "$work/fetch.out" >&2; exit 1; }
grep -q "^http://127.0.0.1:$port/open/z\$" "$work/driver-starts.log" || { echo "FAIL: replaced worker did not run for the allowed path" >&2; exit 1; }

# 8. Per-version policy. The tick module changes on every fetch. One forced sweep under the opt-out
#    stores a marked version, one forced sweep with robots.txt enforced stores an unmarked one, and
#    each read reports the policy of the version it serves.
before=$("$T" versions tick -project driver-gate -json | python3 -c 'import json, sys; print(max(v["version"] for v in json.load(sys.stdin)))')
(cd "$work/proj" && TIDED_ROBOTS_OPT_OUT="127.0.0.1" TIDED_DRIVER_CUSTOM="$work/fake-driver.sh" "$T" sync -once -force >"$work/sync.out" 2>&1) || {
  echo "FAIL: forced opted-out sync failed" >&2; cat "$work/sync.out" >&2; exit 1; }
marked=$((before + 1))
"$T" read tick -project driver-gate > "$work/tick_latest_marked.json"
if (cd "$work/proj" && TIDED_DRIVER_CUSTOM="$work/fake-driver.sh" "$T" sync -once -force >"$work/sync.out" 2>&1); then
  echo "FAIL: sync should report failure once robots.txt is enforced again" >&2
  exit 1
fi
after=$((before + 2))
"$T" versions tick -project driver-gate -json > "$work/tick_versions.json"
"$T" versions tick -project driver-gate > "$work/tick_versions.txt"
"$T" read tick -project driver-gate > "$work/tick_latest.json"
"$T" read tick -project driver-gate -version "$before" > "$work/tick_before.json"
"$T" read tick -project driver-gate -version "$marked" > "$work/tick_marked.json"
"$T" read tick -project driver-gate -version "$after" > "$work/tick_after.json"
"$T" diff tick "$before" "$marked" -project driver-gate -json > "$work/tick_diff_in.json"
"$T" diff tick "$marked" "$after" -project driver-gate > "$work/tick_diff_out.txt"
"$T" grep tick 'tick number' -project driver-gate > "$work/tick_grep.txt"
"$T" grep private-http 'Body text' -project driver-gate > "$work/private_grep.txt"
python3 - "$work" "$before" <<'PY'
import json, os, sys
work, before = sys.argv[1], int(sys.argv[2])
marked, after = before + 1, before + 2
def load(name):
    return json.load(open(os.path.join(work, name), encoding="utf-8"))
def text(name):
    return open(os.path.join(work, name), encoding="utf-8").read()
versions = {v["version"]: v.get("robots_policy", "") for v in load("tick_versions.json")}
assert versions[marked] == "operator_opt_out", versions
assert [n for n, p in versions.items() if p] == [marked], versions
assert versions[before] == "" and versions[after] == "", versions
table = text("tick_versions.txt")
assert "ROBOTS" in table.split("\n")[0] and table.count("operator_opt_out") == 1, table
assert load("tick_latest_marked.json")["robots_policy"] == "operator_opt_out", load("tick_latest_marked.json")
assert "robots_policy" not in load("tick_latest.json"), load("tick_latest.json")
assert "robots_policy" not in load("tick_before.json"), load("tick_before.json")
assert load("tick_marked.json")["robots_policy"] == "operator_opt_out", load("tick_marked.json")
assert "robots_policy" not in load("tick_after.json"), load("tick_after.json")
assert load("tick_diff_in.json")["robots_policy"] == "operator_opt_out", load("tick_diff_in.json")
assert text("tick_diff_out.txt").startswith("(robots_policy=operator_opt_out"), text("tick_diff_out.txt")
assert "robots_policy" not in text("tick_grep.txt").split("\n")[0], text("tick_grep.txt")
assert "robots_policy=operator_opt_out" in text("private_grep.txt").split("\n")[0], text("private_grep.txt")
PY

echo "driver_gate: met"
