#!/bin/sh
# Offline loopback acceptance proof for typed fetch results and `tided fetch -auto`
# (R-61, R-62, docs/design/typed-fetch-results.md):
#   1. `tided fetch <url> -json` answers every result as data: a clean page, a 403, a 429 with
#      Retry-After, a 404, a 503, a script-only shell with a sidebar, a PDF asked for as a page and a robots
#      refusal each carry outcome, reason, status and one next step; a failed fetch still prints
#      the object and exits non-zero; without -json the same answer is one line on stderr.
#      A page that sends its reader on at once (an instant HTML refresh) is followed as one more
#      redirect hop; a refresh on a timer or inside a template, shape=raw and a target robots.txt
#      disallows are not. What a page marks hidden is not in its text, unless the page holds a
#      script, which can show it. A note in the main part of a page is in its text, a sidebar is not.
#   2. `tided fetch <url> -auto` with a browser driver installed: the shell is rendered by one
#      browser fetch and returned; a clean page costs one page request and starts no driver; a 404,
#      a 429 and a robots refusal cost one request and start no driver, and a 429 that asks for a
#      short pause is asked once more after it, which a single fetch leaves to its caller; a 403
#      gets one browser
#      attempt and the refusal is then reported with the sitemap the probe found. An element to
#      wait for (-wait-selector) reaches the driver, and a page that needed none says that nothing
#      waited; without -auto and without an external driver the flag is refused before any
#      request. A driver that turns the request down before it fetches, that cannot be started or
#      that breaks off is set aside: the next one takes over, and with none left the decision goes
#      on as it does without a browser. After a 403 a driver that breaks off has had its one
#      attempt. TIDED's own driver is started before the others.
#   3. `tided fetch <url> -auto` with no browser installed: the shell stays incomplete, the probe
#      runs once and the next step names the sitemap route.
#   4. With TIDED_REAL_GRAPHULA_BIN set, the same decisions come from the graph (by = graph) and
#      match the built-in table.
set -eu
cd "$(dirname "$0")/../.."
export TIDED_ALLOW_LOOPBACK=1

if [ "${TIDED_CI_SKIP_LOOPBACK:-0}" = "1" ]; then
  echo "fetch_outcomes: skipped under TIDED_CI_SKIP_LOOPBACK=1 (requires loopback HTTP)"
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

# Fixture browser driver. It records every source it is started for and the element it was told
# to wait for. For /denied it reports the refusal the way an older driver does (error text plus
# the HTTP status, no outcome); for any other page it returns rendered text and no outcome.
# Started as a driver that reads pages only (fake-pages-only.sh) it turns shape=components down
# before it fetches.
cat > "$work/fake-driver.sh" <<EOF
#!/bin/sh
set -eu
exec python3 -c '
import base64, json, os, sys
req = json.loads(sys.stdin.read())
src = req.get("source", "")
with open("$work/driver-starts.log", "a", encoding="utf-8") as f:
    f.write(src + "\n")
with open("$work/driver-selectors.log", "a", encoding="utf-8") as f:
    f.write(os.environ.get("TIDED_WAIT_SELECTOR", "") + "\n")
kind = os.environ.get("FIXTURE_DRIVER", "serving")
with open("$work/driver-kinds.log", "a", encoding="utf-8") as f:
    f.write(kind + "\n")
if kind == "pages-only" and req.get("shape") == "components":
    print(json.dumps({"error": "shape components: this driver reads pages only", "outcome": "failed_config", "reason": "invalid_request"}))
    sys.exit(0)
if src.endswith("/denied"):
    print(json.dumps({"error": "navigation refused by the site", "status": 403}))
    sys.exit(0)
body = ("Rendered fares table for " + src + ". " + "Row of rendered page text. " * 30).encode("utf-8")
if req.get("shape") == "components":
    body = json.dumps({"components": [{"id": "c%d" % i, "kind": "text", "text": "Row of rendered page text."} for i in range(200)]}).encode("utf-8")
print(json.dumps({
    "files": [{"path": "index", "content": base64.b64encode(body).decode("ascii"), "mime_type": "text/plain"}],
    "final_url": src,
    "content_type": "text/plain",
    "raw_bytes": len(body),
}))
'
EOF
chmod +x "$work/fake-driver.sh"
cat > "$work/fake-pages-only.sh" <<EOF
#!/bin/sh
FIXTURE_DRIVER=pages-only exec "$work/fake-driver.sh"
EOF
cat > "$work/fake-own.sh" <<EOF
#!/bin/sh
FIXTURE_DRIVER=own exec "$work/fake-driver.sh"
EOF
cat > "$work/broken.sh" <<EOF
#!/bin/sh
cat >/dev/null
echo broken >> "$work/driver-kinds.log"
exit 134
EOF
printf '#!/absent/interpreter\n' > "$work/unstartable.sh"
chmod +x "$work/fake-pages-only.sh" "$work/fake-own.sh" "$work/broken.sh" "$work/unstartable.sh"
: > "$work/driver-starts.log"

python3 - "$work" <<'PY' &
import http.server, os, sys, time

work = sys.argv[1]
log_path = os.path.join(work, "requests.log")
first_asked = {}

RICH = ("<!doctype html><html><head><title>Fixture</title></head><body><main><h1>Fixture</h1>"
        + "<p>Kept paragraph of page text that a reader would want to see.</p>" * 12
        + '<a href="/one">one</a><a href="/two">two</a><a href="/three">three</a></main></body></html>')
SHELL = ('<!doctype html><html><head><title>App</title><script src="/app.js"></script>'
         '<script>window.boot()</script></head><body><div id="root"></div><aside>'
         + "The quay is swept every morning. " * 15 + '</aside></body></html>')

class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        pass
    def reply(self, status, ctype, body, extra=None):
        self.send_response(status)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        for k, v in (extra or {}).items():
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(body)
    def do_GET(self):
        with open(log_path, "a", encoding="utf-8") as f:
            f.write(self.path + "\n")
        base = "http://127.0.0.1:%d" % self.server.server_address[1]
        html = "text/html; charset=utf-8"
        if self.path == "/robots.txt":
            self.reply(200, "text/plain", ("User-agent: *\nDisallow: /private/\nSitemap: %s/sitemap.xml\n" % base).encode())
        elif self.path == "/sitemap.xml":
            self.reply(200, "application/xml", ('<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">'
                                               "<url><loc>%s/page</loc></url></urlset>" % base).encode())
        elif self.path == "/page":
            self.reply(200, html, RICH.encode())
        elif self.path == "/shell":
            self.reply(200, html, SHELL.encode())
        elif self.path == "/old":
            self.reply(302, html, b"", {"Location": "/stub"})
        elif self.path == "/stub":
            self.reply(200, html, b'<html><head><meta http-equiv="refresh" content="0; url=guide"></head><body><p>This page has a new address.</p></body></html>')
        elif self.path == "/guide":
            self.reply(200, html, RICH.encode())
        elif self.path == "/timer":
            self.reply(200, html, RICH.replace("<head>", '<head><meta http-equiv="refresh" content="30; url=/guide">').encode())
        elif self.path == "/inert":
            self.reply(200, html, RICH.replace("<body>", '<body><template><meta http-equiv="refresh" content="0; url=/guide"></template><p hidden>Draft: the last boat leaves at noon.</p>').encode())
        elif self.path == "/folded":
            self.reply(200, html, RICH.replace("<body>", '<body><button>When does it leave?</button><p hidden>The last boat leaves at noon.</p><script src="/fold.js"></script>').encode())
        elif self.path == "/notes":
            self.reply(200, html, RICH.replace("<body>", '<body><aside>Sponsored by the quay.</aside><main><aside>Caution: the ramp is steep.</aside></main>').encode())
        elif self.path == "/stub-private":
            self.reply(200, html, b'<html><head><meta http-equiv="refresh" content="0; url=/private/x"></head><body><p>This page has a new address.</p></body></html>')
        elif self.path == "/denied":
            self.reply(403, html, b"<html><body>refused</body></html>")
        elif self.path == "/busy":
            self.reply(429, html, b"<html><body>slow down</body></html>", {"Retry-After": "120"})
        elif self.path.startswith("/soon/"):
            left = first_asked.setdefault(self.path, time.monotonic()) + 1 - time.monotonic()
            if left > 0:
                self.reply(429, html, b"<html><body>slow down</body></html>", {"Retry-After": "1"})
            else:
                self.reply(200, html, RICH.encode())
        elif self.path == "/down":
            self.reply(503, html, b"<html><body>unavailable</body></html>")
        elif self.path == "/file.pdf":
            self.reply(200, "application/pdf", b"%PDF-1.7\n" + bytes(range(256)) * 4)
        else:
            self.reply(404, html, b"<html><body>no such page</body></html>")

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
base="http://127.0.0.1:$port"
absent="$work/absent-driver"

# label=<name> want=<ok|fail> browser=<none|cdp|pages-only|aside|broken|own> graphula=<none|real> run <fetch args...>
# (cdp: the fixture driver is installed as cdp; pages-only: as a cdp that reads pages only; aside:
# as that, and the serving one as playwright; broken: as playwright, after an own driver that cannot
# be started and a cdp that breaks off; own: as cdp, and as TIDED's own driver)
# stdout -> <label>.json, stderr -> <label>.err, requests -> <label>.req, driver starts -> <label>.drv,
# the element each driver start was told to wait for -> <label>.sel, the kind of driver started ->
# <label>.kind
run() {
  : > "$work/requests.log"
  : > "$work/driver-starts.log"
  : > "$work/driver-selectors.log"
  : > "$work/driver-kinds.log"
  cdp="$absent"; playwright="$absent"; own="$absent"
  case "$browser" in
    none) ;;
    cdp) cdp="$work/fake-driver.sh" ;;
    pages-only) cdp="$work/fake-pages-only.sh" ;;
    aside) cdp="$work/fake-pages-only.sh"; playwright="$work/fake-driver.sh" ;;
    broken) own="$work/unstartable.sh"; cdp="$work/broken.sh"; playwright="$work/fake-driver.sh" ;;
    own) cdp="$work/fake-driver.sh"; own="$work/fake-own.sh" ;;
    *) echo "FAIL: $label: no such set of drivers: $browser" >&2; exit 1 ;;
  esac
  gbin="none"
  if [ "$graphula" = "real" ]; then gbin="$TIDED_REAL_GRAPHULA_BIN"; fi
  rc=0
  TIDED_BROWSER=none TIDED_DRIVER_CDP="$cdp" TIDED_DRIVER_PLAYWRIGHT="$playwright" TIDED_DRIVER_BROWSER="$own" \
    TIDED_GRAPHULA_BIN="$gbin" "$T" fetch "$@" >"$work/$label.json" 2>"$work/$label.err" || rc=$?
  cp "$work/requests.log" "$work/$label.req"
  cp "$work/driver-starts.log" "$work/$label.drv"
  cp "$work/driver-selectors.log" "$work/$label.sel"
  cp "$work/driver-kinds.log" "$work/$label.kind"
  if [ "$want" = "ok" ] && [ "$rc" -ne 0 ]; then
    echo "FAIL: $label: expected exit 0, got $rc" >&2; cat "$work/$label.err" >&2; exit 1
  fi
  if [ "$want" = "fail" ] && [ "$rc" -eq 0 ]; then
    echo "FAIL: $label: expected a non-zero exit" >&2; exit 1
  fi
}

# 1. One fetch, typed.
label=plain_page want=ok browser=cdp graphula=none run "$base/page" -json
label=plain_denied want=fail browser=cdp graphula=none run "$base/denied" -json
label=plain_busy want=fail browser=cdp graphula=none run "$base/busy" -json
label=plain_soon want=fail browser=cdp graphula=none run "$base/soon/plain" -json
label=plain_missing want=fail browser=cdp graphula=none run "$base/missing" -json
label=plain_down want=fail browser=cdp graphula=none run "$base/down" -json
label=plain_shell want=ok browser=cdp graphula=none run "$base/shell" -json
label=plain_pdf want=ok browser=cdp graphula=none run "$base/file.pdf" -json
label=plain_robots want=fail browser=cdp graphula=none run "$base/private/x" -json
label=plain_text want=fail browser=cdp graphula=none run "$base/busy"
label=plain_nobrow want=ok browser=none graphula=none run "$base/shell" -json
label=plain_refresh want=ok browser=cdp graphula=none run "$base/old" -json
label=plain_refresh_raw want=ok browser=cdp graphula=none run "$base/stub" -shape raw -json
label=plain_timer want=ok browser=cdp graphula=none run "$base/timer" -json
label=plain_inert want=ok browser=cdp graphula=none run "$base/inert" -json
label=plain_folded want=ok browser=cdp graphula=none run "$base/folded" -json
label=plain_notes want=ok browser=cdp graphula=none run "$base/notes" -json
label=plain_refresh_robots want=fail browser=cdp graphula=none run "$base/stub-private" -json
label=plain_wait want=fail browser=cdp graphula=none run "$base/page" -wait-selector '#fares' -json
label=render_wait want=fail browser=cdp graphula=none run "$base/page" -render -wait-selector '#fares' -json
label=driver_wait want=ok browser=cdp graphula=none run "$base/shell" -driver cdp -wait-selector '#fares' -json

# 2. -auto with a browser driver installed.
label=auto_page want=ok browser=cdp graphula=none run "$base/page" -auto -json
label=auto_shell want=ok browser=cdp graphula=none run "$base/shell" -auto -json
label=auto_denied want=fail browser=cdp graphula=none run "$base/denied" -auto -json
label=auto_missing want=fail browser=cdp graphula=none run "$base/missing" -auto -json
label=auto_busy want=fail browser=cdp graphula=none run "$base/busy" -auto -json
label=auto_soon want=ok browser=cdp graphula=none run "$base/soon/auto" -auto -json
label=auto_robots want=fail browser=cdp graphula=none run "$base/private/x" -auto -json
label=auto_text want=ok browser=cdp graphula=none run "$base/shell" -auto
label=auto_wait want=ok browser=cdp graphula=none run "$base/shell" -auto -wait-selector '#fares' -json
label=auto_unwaited want=ok browser=cdp graphula=none run "$base/page" -auto -wait-selector '#fares' -json
label=auto_aside want=ok browser=aside graphula=none run "$base/shell" -auto -shape components -json
label=auto_broken want=ok browser=broken graphula=none run "$base/shell" -auto -json
label=auto_refused want=ok browser=pages-only graphula=none run "$base/shell" -auto -shape components -json
label=auto_own want=ok browser=own graphula=none run "$base/shell" -auto -json

# 3. -auto with no browser installed.
label=auto_nobrow want=ok browser=none graphula=none run "$base/shell" -auto -json

python3 - "$work" "$base" <<'PY'
import base64, json, os, sys

work, base = sys.argv[1], sys.argv[2]

def load(label):
    with open(os.path.join(work, label + ".json"), encoding="utf-8") as f:
        return json.load(f)

def lines(label, ext):
    with open(os.path.join(work, label + "." + ext), encoding="utf-8") as f:
        return [l for l in f.read().split("\n") if l]

def expect(label, **want):
    got = load(label)
    for k, v in want.items():
        assert got.get(k) == v, "%s: %s = %r, want %r (%s)" % (label, k, got.get(k), v, {x: got.get(x) for x in ("outcome", "reason", "status", "next", "driver", "error")})
    return got

def steps(res):
    out = []
    for h in res.get("hops", []):
        if h["step"] == "fetch":
            out.append("fetch:%s:%s" % (h["driver"], h["outcome"]))
        elif h["step"] == "decide":
            out.append("decide:" + (h.get("action") or h.get("missing")))
        else:
            out.append(h["step"])
    return " ".join(out)

# 1. One fetch, typed.
r = expect("plain_page", outcome="fetched", status=200, next="done", driver="http")
assert "reason" not in r and "error" not in r and r["files"], r
assert r["signals"]["html"]["link_count"] == 3 and r["signals"]["html"]["visible_text_bytes"] >= 400, r["signals"]
assert lines("plain_page", "req") == ["/robots.txt", "/page"], lines("plain_page", "req")

r = expect("plain_denied", outcome="failed_permanent", reason="forbidden", status=403, next="driver:cdp")
assert r["next_command"] == "tided fetch '%s/denied' -driver cdp -json" % base, r["next_command"]
assert "files" not in r and r["error"].endswith("status 403"), r

r = expect("plain_busy", outcome="failed_retryable", reason="rate_limited", status=429, retry_after_s=120, next="wait")
assert "next_command" not in r, r
expect("plain_soon", outcome="failed_retryable", reason="rate_limited", status=429, retry_after_s=1, next="wait")
assert lines("plain_soon", "req") == ["/robots.txt", "/soon/plain"], lines("plain_soon", "req")
expect("plain_missing", outcome="failed_permanent", reason="not_found", status=404, next="relocate",
       next_command="tided discover -mode relocate '%s/missing'" % base)
expect("plain_down", outcome="failed_retryable", reason="server_error", status=503, next="retry")

r = expect("plain_shell", outcome="incomplete", reason="thin_spa_shell", status=200, next="driver:cdp")
assert r["signals"]["html"] == {"visible_text_bytes": 0, "link_count": 0, "script_count": 2}, r["signals"]
expect("plain_nobrow", outcome="incomplete", reason="thin_spa_shell", next="auto",
       next_command="tided fetch '%s/shell' -auto -json" % base)

r = expect("plain_pdf", outcome="incomplete", reason="content_type_mismatch", status=200, next="reader:pdf")
assert r["signals"] == {"source_content_type": "application/pdf"}, r["signals"]

r = expect("plain_robots", outcome="failed_permanent", reason="robots_disallow", next="stop")
assert "status" not in r, r
assert lines("plain_robots", "req") == ["/robots.txt"], "a disallowed path must not be requested: %r" % lines("plain_robots", "req")

# An instant HTML refresh is one more redirect hop; a timer, a declaration inside a template,
# shape=raw and a disallowed target are not.
r = expect("plain_refresh", outcome="fetched", status=200, next="done", driver="http", final_url=base + "/guide")
assert lines("plain_refresh", "req") == ["/robots.txt", "/old", "/stub", "/guide"], lines("plain_refresh", "req")
expect("plain_refresh_raw", outcome="fetched", status=200, final_url=base + "/stub")
assert lines("plain_refresh_raw", "req") == ["/robots.txt", "/stub"], lines("plain_refresh_raw", "req")
expect("plain_timer", outcome="fetched", status=200, final_url=base + "/timer")
assert lines("plain_timer", "req") == ["/robots.txt", "/timer"], lines("plain_timer", "req")
r = expect("plain_inert", outcome="fetched", status=200, next="done", final_url=base + "/inert")
assert lines("plain_inert", "req") == ["/robots.txt", "/inert"], lines("plain_inert", "req")
text = base64.b64decode(r["files"][0]["content"]).decode("utf-8")
assert "Draft" not in text and len(text) > 400, "what a page without a script marks hidden is not in its text: %.200r" % text
r = expect("plain_folded", outcome="fetched", status=200, next="done")
assert "leaves at noon" in base64.b64decode(r["files"][0]["content"]).decode("utf-8"), "a page with a script keeps what it marks hidden: a script can show it"
r = expect("plain_notes", outcome="fetched", status=200, next="done")
text = base64.b64decode(r["files"][0]["content"]).decode("utf-8")
assert "the ramp is steep" in text and "Sponsored" not in text, "a note is read and a sidebar is not: %.200r" % text
expect("plain_refresh_robots", outcome="failed_permanent", reason="robots_disallow", next="stop")
assert lines("plain_refresh_robots", "req") == ["/robots.txt", "/stub-private"], "a disallowed refresh target must not be requested: %r" % lines("plain_refresh_robots", "req")

# An element to wait for needs a driver that can wait: refused before any request otherwise.
for label in ("plain_wait", "render_wait"):
    r = expect(label, outcome="failed_config", reason="invalid_request", next="fix_config")
    assert "-wait-selector" in r["error"] and "-driver" in r["error"], r["error"]
    assert lines(label, "req") == [] and lines(label, "drv") == [], "%s: a refused command asks for nothing: %r %r" % (label, lines(label, "req"), lines(label, "drv"))
r = expect("driver_wait", outcome="fetched", driver="cdp")
assert lines("driver_wait", "sel") == ["#fares"], "the driver was not given the element to wait for: %r" % lines("driver_wait", "sel")

assert os.path.getsize(os.path.join(work, "plain_text.json")) == 0, "a failed fetch without -json prints nothing on stdout"
err = "\n".join(lines("plain_text", "err"))
assert "outcome=failed_retryable reason=rate_limited status=429 retry_after_s=120 next=wait" in err, err

for label in ("plain_page", "plain_denied", "plain_busy", "plain_missing", "plain_down", "plain_shell", "plain_pdf", "plain_robots"):
    assert lines(label, "drv") == [], "%s: a plain fetch must not start a browser driver" % label
    assert "hops" not in load(label), label

# 2. -auto with a browser driver installed.
r = expect("auto_page", outcome="fetched", next="done", driver="http")
assert steps(r) == "fetch:http:fetched", steps(r)
assert lines("auto_page", "req") == ["/robots.txt", "/page"] and lines("auto_page", "drv") == [], (lines("auto_page", "req"), lines("auto_page", "drv"))

r = expect("auto_shell", outcome="fetched", next="done", driver="cdp")
assert steps(r) == "fetch:http:incomplete decide:escalate_browser_driver fetch:cdp:fetched decide:adopt_page", steps(r)
assert lines("auto_shell", "drv") == [base + "/shell"], lines("auto_shell", "drv")
assert all(h.get("by") == "table" for h in r["hops"] if h["step"] == "decide"), r["hops"]
assert base64.b64decode(r["files"][0]["content"]).decode().startswith("Rendered fares table"), r["files"][0]
# The keeper checked robots.txt before the driver ran, in its own child: two robots.txt reads.
assert lines("auto_shell", "req") == ["/robots.txt", "/shell", "/robots.txt"], lines("auto_shell", "req")

r = expect("auto_denied", outcome="failed_permanent", reason="forbidden", status=403, driver="http", next="discover_surface")
assert steps(r) == "fetch:http:failed_permanent decide:escalate_browser_driver fetch:cdp:failed_permanent decide:feed_count probe decide:run_surface", steps(r)
assert lines("auto_denied", "drv") == [base + "/denied"], "one browser attempt for a 403: %r" % lines("auto_denied", "drv")
assert r["candidates"] == [{"url": base + "/sitemap.xml", "kind": "sitemap", "recommended_shape": "raw"}], r["candidates"]
assert r["next_command"] == "tided discover -mode surface '%s/denied'" % base, r["next_command"]
assert "files" not in r, r

for label, reason, nxt, action in (
    ("auto_missing", "not_found", "relocate", "run_relocate"),
    ("auto_busy", "rate_limited", "wait", "backoff_retry"),
    ("auto_robots", "robots_disallow", "stop", "stop_robots_disallow"),
):
    r = expect(label, reason=reason, next=nxt, driver="http")
    assert [h.get("action") for h in r["hops"] if h["step"] == "decide"] == [action], r["hops"]
    assert len(r["hops"]) == 2 and lines(label, "drv") == [], "%s: one request, no driver, no probe: %r" % (label, r["hops"])
assert lines("auto_robots", "req") == ["/robots.txt"], lines("auto_robots", "req")
assert lines("auto_missing", "req") == ["/robots.txt", "/missing"], lines("auto_missing", "req")

# A source that asks for a short pause is asked once more after it.
r = expect("auto_soon", outcome="fetched", status=200, next="done", driver="http")
assert steps(r) == "fetch:http:failed_retryable fetch:http:fetched" and r["hops"][0]["note"] == "asked again after 1s", r["hops"]
assert lines("auto_soon", "req") == ["/robots.txt", "/soon/auto"] * 2 and lines("auto_soon", "drv") == [], (lines("auto_soon", "req"), lines("auto_soon", "drv"))

# Under -auto the element to wait for travels with the browser fetch.
r = expect("auto_wait", outcome="fetched", next="done", driver="cdp")
assert steps(r) == "fetch:http:incomplete decide:escalate_browser_driver fetch:cdp:fetched decide:adopt_page", steps(r)
assert lines("auto_wait", "sel") == ["#fares"], "the driver -auto started was not given the element to wait for: %r" % lines("auto_wait", "sel")
assert "note" not in r["hops"][0], r["hops"][0]
# A page the plain fetch reads starts no driver, so nothing waited, and the answer says so.
r = expect("auto_unwaited", outcome="fetched", next="done", driver="http")
assert steps(r) == "fetch:http:fetched" and lines("auto_unwaited", "drv") == [], (steps(r), lines("auto_unwaited", "drv"))
assert r["hops"][0]["note"].startswith("not waited for #fares: "), r["hops"][0]

# A driver that does not serve the request has fetched nothing, and the next one makes the one
# browser fetch.
def set_aside(r):
    notes = [h.get("note", "") for h in r["hops"] if h.get("driver") == "cdp"]
    assert len(notes) == 1 and notes[0].startswith("set aside") and "this driver reads pages only" in notes[0], notes
r = expect("auto_aside", outcome="fetched", next="done", driver="playwright")
assert steps(r) == "fetch:http:incomplete decide:escalate_browser_driver fetch:cdp:failed_config fetch:playwright:fetched decide:adopt_page", steps(r)
assert lines("auto_aside", "kind") == ["pages-only", "serving"], lines("auto_aside", "kind")
set_aside(r)
# The driver that was set aside cost one robots.txt read and no page request.
assert lines("auto_aside", "req") == ["/robots.txt", "/shell", "/robots.txt", "/robots.txt"], lines("auto_aside", "req")
# So has a driver that cannot be started, and one that breaks off gave no answer.
r = expect("auto_broken", outcome="fetched", next="done", driver="playwright")
assert steps(r) == "fetch:http:incomplete decide:escalate_browser_driver fetch:browser:failed_config fetch:cdp:failed_retryable fetch:playwright:fetched decide:adopt_page", steps(r)
assert r["hops"][2]["reason"] == "driver_unavailable" and r["hops"][2]["note"].startswith("set aside, the page was not fetched: "), r["hops"][2]
assert r["hops"][3]["note"].startswith("set aside, it gave no answer: "), r["hops"][3]
assert lines("auto_broken", "kind") == ["broken", "serving"], "each driver is started once: %r" % lines("auto_broken", "kind")
# With no other driver no browser read the page, and the decision goes on as it does without one.
r = expect("auto_refused", outcome="incomplete", reason="thin_spa_shell", driver="http", next="discover_surface")
assert steps(r) == "fetch:http:incomplete decide:escalate_browser_driver fetch:cdp:failed_config decide:feed_count probe decide:run_surface", steps(r)
set_aside(r)

# TIDED's own driver is started first.
r = expect("auto_own", outcome="fetched", next="done", driver="browser")
assert steps(r) == "fetch:http:incomplete decide:escalate_browser_driver fetch:browser:fetched decide:adopt_page", steps(r)
assert lines("auto_own", "kind") == ["own"], lines("auto_own", "kind")

err = lines("auto_text", "err")
assert len(err) == 5, err
assert err[0].startswith("auto: fetch http -> incomplete (thin_spa_shell) status=200 content_bytes="), err
assert err[1] == "auto: decide (table) -> escalate_browser_driver", err
assert err[2].startswith("auto: fetch cdp -> fetched content_bytes="), err
assert err[3] == "auto: decide (table) -> adopt_page", err
assert err[4] == "fetch: title=App", err
with open(os.path.join(work, "auto_text.json"), encoding="utf-8") as f:
    assert f.read().startswith("Rendered fares table"), "-auto without -json prints the page"

# 3. -auto with no browser installed.
r = expect("auto_nobrow", outcome="incomplete", reason="thin_spa_shell", driver="http", next="discover_surface")
assert steps(r) == "fetch:http:incomplete decide:feed_count probe decide:run_surface", steps(r)
probe = [h for h in r["hops"] if h["step"] == "probe"][0]
assert probe["robots_outcome"] == "explicit_allow" and probe["feed_count"] == 0 and probe["sitemap_count"] == 1, probe
assert lines("auto_nobrow", "drv") == [], lines("auto_nobrow", "drv")
print("fetch_outcomes: typed results and -auto verified against the built-in table")
PY

# 4. The same decisions through a real graphula binary, when the operator supplies one.
if [ -n "${TIDED_REAL_GRAPHULA_BIN:-}" ] && [ -x "${TIDED_REAL_GRAPHULA_BIN:-}" ]; then
  label=graph_shell want=ok browser=cdp graphula=real run "$base/shell" -auto -json
  label=graph_nobrow want=ok browser=none graphula=real run "$base/shell" -auto -json
  label=graph_denied want=fail browser=cdp graphula=real run "$base/denied" -auto -json
  label=graph_file want=ok browser=cdp graphula=real run "$base/shell" -auto -json -graph "$PWD/examples/policy-gate/fetch-escalation.graphula.json"
  python3 - "$work" <<'PY'
import json, os, sys
work = sys.argv[1]
def load(label):
    with open(os.path.join(work, label + ".json"), encoding="utf-8") as f:
        return json.load(f)
def decisions(res):
    return [(h.get("action"), h.get("missing")) for h in res["hops"] if h["step"] == "decide"]
for graph, table in (("graph_shell", "auto_shell"), ("graph_nobrow", "auto_nobrow"), ("graph_denied", "auto_denied"), ("graph_file", "auto_shell")):
    g, t = load(graph), load(table)
    assert all(h["by"] == "graph" for h in g["hops"] if h["step"] == "decide"), "%s: decisions must come from the graph: %r" % (graph, g["hops"])
    assert decisions(g) == decisions(t), "%s: graph %r, table %r" % (graph, decisions(g), decisions(t))
    for k in ("outcome", "reason", "next", "driver"):
        assert g.get(k) == t.get(k), "%s: %s graph=%r table=%r" % (graph, k, g.get(k), t.get(k))
print("fetch_outcomes: real graphula decisions match the built-in table")
PY
fi

# A graph the operator names is never replaced by the built-in table.
label=named_graph want=fail browser=cdp graphula=none run "$base/shell" -auto -json -graph "$PWD/examples/policy-gate/fetch-escalation.graphula.json"
grep -q "graphula" "$work/named_graph.err" || { echo "FAIL: a named graph without a graphula binary must say so" >&2; cat "$work/named_graph.err" >&2; exit 1; }
[ ! -s "$work/named_graph.drv" ] || { echo "FAIL: no driver may start when the named graph cannot be evaluated" >&2; exit 1; }

echo "fetch_outcomes: met"
