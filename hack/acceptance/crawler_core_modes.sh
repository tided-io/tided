#!/bin/sh
# Offline synthetic fixture acceptance proof for Modular Crawler Core Modes:
#   1. capture="package" + tools=["redirect_trace", "screenshot"] + render_wait="1250ms":
#      - Traces multi-hop HTTP redirects (302 -> 301 -> 200), redacts Set-Cookie values (names only),
#        detects static <meta http-equiv="refresh"> and JS redirect declarations
#      - Captures viewport PNG via fixture browser verifying --virtual-time-budget=1250 and --window-size=1440,900
#      - Atomically stores index, raw.html, components.json, links.txt, redirects.json, screenshot.png
#      - Emits typed Graphula-ready features in index and withholds binary PNG cleanly on read
#   2. capture="screenshot": fails closed with `errored: no browser` under TIDED_BROWSER=none, succeeds with fixture browser
#   3. External driver="custom": fails closed when uninstalled, succeeds via TIDED_DRIVER_CUSTOM inside isolated sandbox
#   4. Bounded MCP `tided_read` serves package index and sibling paths cleanly
set -eu
cd "$(dirname "$0")/../.."
export TIDED_ALLOW_LOOPBACK=1

if [ "${TIDED_CI_SKIP_LOOPBACK:-0}" = "1" ]; then
  echo "crawler_core_modes: skipped under TIDED_CI_SKIP_LOOPBACK=1 (requires loopback HTTP)"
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

# Fixture browser recording args and emitting valid PNG bytes for --screenshot=<path>. Modules are
# fetched concurrently, so each start records its args in a file of its own.
cat > "$work/fake-browser.sh" <<EOF
#!/bin/sh
set -eu
printf '%s\n' "\$@" > "$work/browser-args.\$\$.txt"
shot=""
for arg in "\$@"; do
  case "\$arg" in
    --screenshot=*) shot="\${arg#--screenshot=}" ;;
  esac
done
if [ -n "\$shot" ]; then
  python3 - "\$shot" <<'PY'
import sys
# Minimal valid 1x1 PNG header + payload
png = b"\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00\x90wS\xde\x00\x00\x00\x00IEND\xaeB\x60\x82"
with open(sys.argv[1], "wb") as f:
    f.write(png)
PY
  exit 0
fi
printf '<!doctype html><html><body><h1>Rendered Page</h1></body></html>'
EOF
chmod +x "$work/fake-browser.sh"

# Fixture external fetch-worker driver verifying stripped env and receiving render_wait_ms
cat > "$work/fake-driver.sh" <<'EOF'
#!/bin/sh
set -eu
if [ "${1:-}" != "fetch-worker" ]; then
  echo "expected fetch-worker subcommand" >&2
  exit 2
fi
if [ -n "${TIDED_HOME:-}" ]; then
  echo "TIDED_HOME leaked into external driver" >&2
  exit 3
fi
exec python3 -c '
import base64, json, sys
req = json.loads(sys.stdin.read())
body = json.dumps({
    "driver_echo": req.get("driver"),
    "render_wait_ms": req.get("render_wait_ms"),
    "source": req.get("source"),
}).encode("utf-8")
print(json.dumps({
    "files": [{"path": "index", "content": base64.b64encode(body).decode("ascii"), "mime_type": "application/json"}],
    "final_url": req.get("source"),
    "content_type": "application/json",
    "raw_bytes": len(body),
}))
'
EOF
chmod +x "$work/fake-driver.sh"

# Loopback HTTP server with 2-hop redirect chain + Set-Cookie + static HTML redirects + table/media/control
python3 - "$work" <<'PY' &
import http.server, os, sys

work = sys.argv[1]
port_path = os.path.join(work, "port")

HTML = """<!doctype html>
<html lang="en">
<head>
  <title>Fares &amp; Redirect Fixture</title>
  <meta http-equiv="refresh" content="10; url=/promo">
  <script>if (false) { location.replace("/js-hop"); }</script>
</head>
<body>
  <main>
    <h1>Global Fares</h1>
    <figure><img src="/img/cabin.jpg" alt="Oak"><figcaption>Oak cabin</figcaption></figure>
    <table>
      <caption>Routes</caption>
      <thead><tr><th>Route</th><th>Fare</th></tr></thead>
      <tbody><tr><td>SLC-TYO</td><td><span>USD</span> <b>540</b></td></tr></tbody>
    </table>
    <input type="password" name="pw" value="NEVER_LEAK_PW">
    <a href="/deals">All Deals</a>
  </main>
</body>
</html>
""".encode("utf-8")

class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        pass
    def do_GET(self):
        if self.path == "/robots.txt":
            b = b"User-agent: *\nAllow: /\n"
            self.send_response(200)
            self.send_header("Content-Type", "text/plain")
            self.send_header("Content-Length", str(len(b)))
            self.end_headers()
            self.wfile.write(b)
            return
        if self.path == "/start":
            self.send_response(302)
            self.send_header("Location", "/mid")
            self.send_header("Set-Cookie", "sid=SECRET_COOKIE_VAL_99; HttpOnly")
            self.end_headers()
            return
        if self.path == "/mid":
            self.send_response(301)
            self.send_header("Location", "/landing")
            self.end_headers()
            return
        if self.path == "/landing":
            self.send_response(200)
            self.send_header("Content-Type", "text/html; charset=utf-8")
            self.send_header("ETag", '"pkg-v1"')
            self.send_header("Content-Length", str(len(HTML)))
            self.end_headers()
            self.wfile.write(HTML)
            return
        self.send_response(404)
        self.end_headers()

srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
with open(port_path, "w", encoding="utf-8") as f:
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

mkdir -p "$work/proj"
cat > "$work/proj/tided.toml" <<EOF
[project]
name = "core-gate"

[budget]
bytes_per_fetch = "2MB"
bytes_per_read = "128KB"
tokens_per_read = 16000
tokens_per_day = 200000

[[module]]
name = "fares-pkg"
source = "http://127.0.0.1:$port/start"
schedule = "1h"
shape = "components"
parsers = ["text", "tables", "media", "controls"]
render_wait = "1250ms"
capture = "package"
tools = ["redirect_trace", "screenshot"]
host_interval = "5ms"

[[module]]
name = "shot-only"
source = "http://127.0.0.1:$port/landing"
schedule = "1h"
render_wait = "900ms"
capture = "screenshot"
host_interval = "5ms"

[[module]]
name = "ext-custom"
source = "http://127.0.0.1:$port/landing"
schedule = "1h"
driver = "custom"
render_wait = "1800ms"
EOF

# 1. Fail-closed checks when browser and external driver are absent
if (cd "$work/proj" && TIDED_BROWSER=none TIDED_DRIVER_CUSTOM="" "$T" sync -once >/dev/null 2>&1); then
  echo "FAIL: sync should fail closed when browser and external driver are absent" >&2
  exit 1
fi
"$T" status -project core-gate -json > "$work/status_fail.json"
python3 - "$work/status_fail.json" <<'PY'
import json, sys
st = {m["name"]: m for m in json.load(open(sys.argv[1], "r", encoding="utf-8"))}
assert st["shot-only"]["stale"] is True and any("no browser" in e for e in st["shot-only"]["errors"]), st["shot-only"]
assert st["ext-custom"]["stale"] is True and any("not installed" in e for e in st["ext-custom"]["errors"]), st["ext-custom"]
PY

# 2. Full green sync with fixture browser + external driver
(cd "$work/proj" && TIDED_BROWSER="$work/fake-browser.sh" TIDED_DRIVER_CUSTOM="$work/fake-driver.sh" "$T" sync -once >/dev/null)

"$T" read fares-pkg -project core-gate -max-bytes 65536 > "$work/pkg_index.json"
"$T" read fares-pkg -project core-gate -path redirects.json -max-bytes 65536 > "$work/pkg_redir.json"
"$T" read fares-pkg -project core-gate -path components.json -max-bytes 65536 > "$work/pkg_comp.json"
"$T" read fares-pkg -project core-gate -path screenshot.png -max-bytes 65536 > "$work/pkg_shot.json"
"$T" read shot-only -project core-gate -max-bytes 65536 > "$work/shot_index.json"
"$T" read ext-custom -project core-gate -max-bytes 65536 > "$work/ext_index.json"

python3 - "$work/pkg_index.json" "$work/pkg_redir.json" "$work/pkg_comp.json" "$work/pkg_shot.json" "$work/shot_index.json" "$work/ext_index.json" "$work" <<'PY'
import glob, json, os, sys

pkg_env = json.load(open(sys.argv[1], "r", encoding="utf-8"))
assert pkg_env["content_type"] == "application/json" and pkg_env.get("binary", False) is False
pkg = json.loads(pkg_env["content"])
assert pkg["schema"] == "tided.capture-package/v1"
assert pkg["render_wait_ms"] == 1250
paths = [a["path"] for a in pkg["artifacts"]]
for req in ("components.json", "links.txt", "raw.html", "redirects.json", "screenshot.png"):
    assert req in paths, paths
f = pkg["features"]
assert f["redirect_hops"] == 3 and f["meta_refresh_count"] == 1 and f["js_redirect_indicator_count"] == 1, f
assert f["tables_count"] == 1 and f["media_count"] == 1 and f["controls_count"] == 1 and f["screenshot_captured"] is True, f

redir_env = json.load(open(sys.argv[2], "r", encoding="utf-8"))
assert "SECRET_COOKIE_VAL_99" not in redir_env["content"], "cookie value leaked"
redir = json.loads(redir_env["content"])
assert redir["schema"] == "tided.redirect-trace/v1" and redir["hop_count"] == 3
assert redir["hops"][0]["set_cookie_names"] == ["sid"], redir["hops"][0]
assert redir["meta_refresh_targets"][0]["delay_seconds"] == 10
assert "location.replace" in redir["js_redirect_indicators"]

comp_env = json.load(open(sys.argv[3], "r", encoding="utf-8"))
assert "NEVER_LEAK_PW" not in comp_env["content"], "password leaked"
comp = json.loads(comp_env["content"])
assert comp["coverage"]["scripts"] == "not_requested"
assert comp["tables"][0]["rows"][0][1] == "USD 540"

shot_bin_env = json.load(open(sys.argv[4], "r", encoding="utf-8"))
assert shot_bin_env["binary"] is True and shot_bin_env["content"] == "" and shot_bin_env["bytes"] > 0 and len(shot_bin_env["sha256"]) == 64

shot_only = json.loads(json.load(open(sys.argv[5], "r", encoding="utf-8"))["content"])
assert shot_only["schema"] == "tided.capture-screenshot/v1" and shot_only["render_wait_ms"] == 900

ext_doc = json.loads(json.load(open(sys.argv[6], "r", encoding="utf-8"))["content"])
assert ext_doc["driver_echo"] == "custom" and ext_doc["render_wait_ms"] == 1800

starts = [open(p, "r", encoding="utf-8").read() for p in sorted(glob.glob(os.path.join(sys.argv[7], "browser-args.*.txt")))]
assert starts, "the fixture browser was never started"
budgets = set()
for bargs in starts:
    assert "--window-size=1440,900" in bargs, bargs
    budgets.update(l for l in bargs.split("\n") if l.startswith("--virtual-time-budget="))
assert budgets == {"--virtual-time-budget=900", "--virtual-time-budget=1250"}, budgets
PY

# 3. Bounded MCP read of package index and sibling redirects.json
python3 - "$T" "$work/proj" <<'PY'
import json, subprocess, sys
tided_bin, proj_dir = sys.argv[1], sys.argv[2]
proc = subprocess.Popen(
    [tided_bin, "mcp", "-project", "core-gate"],
    cwd=proj_dir,
    stdin=subprocess.PIPE,
    stdout=subprocess.PIPE,
    stderr=subprocess.PIPE,
    text=True,
)
def send(obj):
    proc.stdin.write(json.dumps(obj) + "\n")
    proc.stdin.flush()

send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {
    "protocolVersion": "2025-06-18",
    "capabilities": {},
    "clientInfo": {"name": "core-modes-gate", "version": "0.1"},
}})
assert "result" in json.loads(proc.stdout.readline())
send({"jsonrpc": "2.0", "method": "notifications/initialized"})

def unwrap(resp):
    blocks = resp["result"]["content"]
    meta = json.loads(blocks[0]["text"])
    assert meta["framing"] == "delimited" and meta["delimiter_id"]
    nonce = meta["delimiter_id"]
    fenced = blocks[1]["text"]
    open_tag = f'<tided-data id="{nonce}">\n'
    close_tag = f'\n</tided-data id="{nonce}">'
    return meta, fenced[fenced.index(open_tag) + len(open_tag):fenced.rindex(close_tag)]

send({"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {
    "name": "tided_read",
    "arguments": {"module": "fares-pkg", "max_bytes": 32768},
}})
_, body1 = unwrap(json.loads(proc.stdout.readline()))
assert json.loads(body1)["schema"] == "tided.capture-package/v1"

send({"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {
    "name": "tided_read",
    "arguments": {"module": "fares-pkg", "path": "redirects.json", "max_bytes": 32768},
}})
_, body2 = unwrap(json.loads(proc.stdout.readline()))
assert json.loads(body2)["schema"] == "tided.redirect-trace/v1"

proc.stdin.close()
proc.wait(timeout=10)
assert proc.returncode == 0, proc.stderr.read()
PY

echo "crawler_core_modes: met"
