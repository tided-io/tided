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
    def log_message(self, fmt, *args):
        pass
    def do_GET(self):
        with open(log_path, "a", encoding="utf-8") as f:
            f.write(self.path + "\n")
        if self.path == "/robots.txt":
            b = b"User-agent: *\nDisallow: /private/\n"
            ct = "text/plain"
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

echo "driver_gate: met"
