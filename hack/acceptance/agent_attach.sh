#!/bin/sh
# Offline loopback acceptance proof for agent attachment (R-64 to R-67,
# docs/design/agent-attach.md, DR-012):
#   1. The default `tided mcp` server sends instructions that name the project and the command to
#      run for a page that is not kept, and lists six read tools. `-default-project` names the
#      project where no manifest is found.
#   2. `tided mcp -fetch` adds `tided_fetch`: a page is fetched once and stored, a second call is
#      answered from the store with no new request, a long page is read on with `start`, a path
#      `robots.txt` disallows is refused with no request for it, `-fetch-allow` refuses a host
#      outside the list before any request and a redirect that leaves the list, a page that asks
#      for a short pause is asked once more within the call, and `-fetch-per-day` is a ceiling per
#      harness.
#   3. `tided agent install` against a temporary project and home: a dry run leaves the tree
#      byte-identical, an install changes TIDED's own entries only and keeps the file as it was,
#      a second run changes nothing, the registration it wrote starts a working server, and
#      `uninstall` restores the earlier bytes. A user-level Claude Code registration goes through
#      the `claude` command.
#   4. `tided agent rules -file` writes one block and a second run changes nothing; `tided agent
#      hook` answers a failed `curl` with the call to make and stays silent for a command that
#      worked.
set -eu
cd "$(dirname "$0")/../.."
export TIDED_ALLOW_LOOPBACK=1

if [ "${TIDED_CI_SKIP_LOOPBACK:-0}" = "1" ]; then
  echo "agent_attach: skipped under TIDED_CI_SKIP_LOOPBACK=1 (requires loopback HTTP)"
  exit 0
fi

work=$(mktemp -d)
export TIDED_HOME="$work/store"
cleanup() {
  if [ -n "${httpd:-}" ]; then
    kill "$httpd" 2>/dev/null || true
    wait "$httpd" 2>/dev/null || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT

mkdir -p "$work/bin" "$work/empty" "$work/proj" "$work/home"
CGO_ENABLED=0 go build -o "$work/bin/tided" ./cmd/tided
T="$work/bin/tided"

python3 - "$work" <<'PY' &
import http.server, os, sys, time

work = sys.argv[1]
first_asked = {}
log_path = os.path.join(work, "requests.log")
PAGE = ("<!doctype html><html><head><title>Fixture</title></head><body><main><h1>Fixture</h1>"
        + "<p>Kept paragraph of page text that a reader would want to see.</p>" * 12
        + '<a href="/one">one</a><a href="/two">two</a><a href="/three">three</a></main></body></html>')
LONG = ("<!doctype html><html><head><title>Long</title></head><body><main><h1>Long</h1>"
        + "".join("<p>Paragraph %04d of a long page of text.</p>" % i for i in range(400))
        + '<a href="/one">one</a><a href="/two">two</a><a href="/three">three</a></main></body></html>')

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
        port = self.server.server_address[1]
        html = "text/html; charset=utf-8"
        if self.path == "/robots.txt":
            self.reply(200, "text/plain", b"User-agent: *\nDisallow: /private/\n")
        elif self.path in ("/page", "/second"):
            self.reply(200, html, PAGE.encode())
        elif self.path == "/long":
            self.reply(200, html, LONG.encode())
        elif self.path == "/soon":
            left = first_asked.setdefault(self.path, time.monotonic()) + 1 - time.monotonic()
            if left > 0:
                self.reply(429, html, b"<html><body>slow down</body></html>", {"Retry-After": "1"})
            else:
                self.reply(200, html, PAGE.encode())
        elif self.path == "/leaves":
            # An open redirect on a listed host: the target is another host name.
            self.reply(302, html, b"", {"Location": "http://localhost:%d/page" % port})
        else:
            self.reply(404, html, b"<html><body>no such page</body></html>")

srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
with open(os.path.join(work, "port"), "w", encoding="utf-8") as f:
    f.write(str(srv.server_address[1]))
srv.serve_forever()
PY
httpd=$!
for _ in $(seq 1 50); do [ -s "$work/port" ] && break; sleep 0.1; done
[ -s "$work/port" ] || { echo "agent_attach: fixture site did not start"; exit 1; }
port=$(cat "$work/port")
base="http://127.0.0.1:$port"

# A small MCP client over stdio: start a server command, initialize, then call tools.
cat > "$work/mcp.py" <<'PY'
import json, subprocess

class Server:
    def __init__(self, argv, cwd, client="gate"):
        self.p = subprocess.Popen(argv, cwd=cwd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=subprocess.DEVNULL, text=True)
        self.n = 0
        self.init = self.rpc("initialize", {"protocolVersion": "2025-06-18", "capabilities": {},
                                            "clientInfo": {"name": client, "version": "0"}})
        self.send({"jsonrpc": "2.0", "method": "notifications/initialized"})
    def send(self, o):
        self.p.stdin.write(json.dumps(o) + "\n"); self.p.stdin.flush()
    def rpc(self, method, params=None):
        self.n += 1
        msg = {"jsonrpc": "2.0", "id": self.n, "method": method}
        if params is not None:
            msg["params"] = params
        self.send(msg)
        while True:
            reply = json.loads(self.p.stdout.readline())
            if reply.get("id") == self.n:
                assert "result" in reply, reply
                return reply["result"]
    def tools(self):
        return sorted(t["name"] for t in self.rpc("tools/list")["tools"])
    def fetch(self, url, **more):
        result = self.rpc("tools/call", {"name": "tided_fetch", "arguments": dict(url=url, **more)})
        assert not result.get("isError"), result
        blocks = [c["text"] for c in result["content"]]
        return json.loads(blocks[0]), blocks[1:]
    def close(self):
        self.p.stdin.close(); self.p.wait(timeout=10)
PY

echo "agent_attach: 1. default server"
python3 - "$T" "$work" <<'PY'
import sys
sys.path.insert(0, sys.argv[2])
from mcp import Server
T, work = sys.argv[1], sys.argv[2]
s = Server([T, "mcp", "-default-project", "notes"], work + "/empty")
text = s.init.get("instructions", "")
assert '"notes"' in text and "tided fetch <url> -auto -json" in text and "tided_fetch" not in text, text
assert 0 < len(text.encode()) <= 2000, len(text)
assert s.tools() == ["tided_diff", "tided_grep", "tided_list", "tided_read", "tided_removals", "tided_versions"], s.tools()
s.close()
PY

echo "agent_attach: 2. tided mcp -fetch"
# A host list that is given and empty is a mistake, such as a variable that was not set: the
# server stops at start and never runs with the tool held to no host.
if "$T" mcp -fetch -fetch-allow "" < /dev/null > "$work/blank-allow.out" 2>&1; then echo "agent_attach: a blank -fetch-allow started the server"; exit 1; fi
grep -q "host list is empty" "$work/blank-allow.out" || { echo "agent_attach: a blank -fetch-allow was refused without saying why"; cat "$work/blank-allow.out"; exit 1; }
python3 - "$T" "$work" "$base" "$port" <<'PY'
import sys
sys.path.insert(0, sys.argv[2])
from mcp import Server
T, work, base, port = sys.argv[1:5]
log = work + "/requests.log"
def count(path):
    try:
        return sum(1 for line in open(log, encoding="utf-8") if line.strip() == path)
    except FileNotFoundError:
        return 0

s = Server([T, "mcp", "-default-project", "notes", "-fetch"], work + "/empty", client="gate-fetch")
text = s.init.get("instructions", "")
assert "tided_fetch" in text and 0 < len(text.encode()) <= 2000, text
assert "tided_fetch" in s.tools() and len(s.tools()) == 7, s.tools()

meta, blocks = s.fetch(base + "/page")
f = meta["fetch"]
assert (f["outcome"], f["status"], f["next"], f["cached"]) == ("fetched", 200, "done", False), f
assert f["fetches_today"] == 1 and meta["framing"] == "delimited", meta
assert "Kept paragraph of page text" in blocks[0] and '<tided-data id="' in blocks[0], blocks[0][:200]
assert ">\ntitle: Fixture\n\n" in blocks[0], blocks[0][:200]
assert count("/page") == 1 and count("/robots.txt") == 1

# A second call is answered from the store: no request, no fetch counted.
meta, blocks = s.fetch(base + "/page")
assert meta["fetch"]["cached"] is True and meta["fetch"]["fetches_today"] == 1, meta["fetch"]
assert count("/page") == 1, "a cached answer made a request"

# A long page is read on with start, with no further request.
meta, blocks = s.fetch(base + "/long", max_bytes=600)
f = meta["fetch"]
assert f["outcome"] == "fetched" and f["more"] is True and f["next_start"] > 0, f
first = blocks[0]
meta, blocks = s.fetch(base + "/long", start=f["next_start"], max_bytes=600)
assert meta["fetch"]["cached"] is True and blocks[0] != first and "Paragraph" in blocks[0], meta["fetch"]
assert count("/long") == 1, "a continued read made a request"

# A path robots.txt disallows is refused with no request for it.
meta, blocks = s.fetch(base + "/private/notes")
f = meta["fetch"]
assert (f["outcome"], f["reason"], f["next"]) == ("failed_permanent", "robots_disallow", "stop"), f
assert count("/private/notes") == 0 and not blocks, "a disallowed path was requested or returned"

# An address that is not a web address is answered as data and is not echoed.
meta, blocks = s.fetch("file:///etc/passwd")
f = meta["fetch"]
assert (f["outcome"], f["reason"], f["next"]) == ("failed_config", "invalid_request", "fix_config"), f
assert "passwd" not in str(meta), meta
s.close()

# The host list: a host outside it is refused before any request, and a redirect that leaves
# the list ends the fetch.
s = Server([T, "mcp", "-default-project", "notes", "-fetch", "-fetch-allow", "127.0.0.1"], work + "/empty", client="gate-allow")
before = count("/page")
meta, _ = s.fetch("http://localhost:%s/page" % port)
assert meta["fetch"].get("refused") == "fetch_host_not_allowed", meta["fetch"]
meta, blocks = s.fetch(base + "/leaves")
assert meta["fetch"]["reason"] == "redirect_refused" and not blocks, meta["fetch"]
assert count("/page") == before, "a request left the host list"
meta, _ = s.fetch(base + "/second")
assert meta["fetch"]["outcome"] == "fetched", meta["fetch"]
# A page that asks for a short pause is asked once more after it, in one call that counts once.
counted = meta["fetch"]["fetches_today"]
meta, blocks = s.fetch(base + "/soon")
f = meta["fetch"]
assert (f["outcome"], f["next"], f["fetches_today"]) == ("fetched", "done", counted + 1) and blocks, f
assert count("/soon") == 2, "the page was requested %d times" % count("/soon")
s.close()

# The daily ceiling is per harness.
s = Server([T, "mcp", "-default-project", "notes", "-fetch", "-fetch-per-day", "1", "-fetch-ttl", "0s"], work + "/empty", client="gate-ceiling")
meta, _ = s.fetch(base + "/page")
assert meta["fetch"]["outcome"] == "fetched", meta["fetch"]
seen = count("/second")
meta, blocks = s.fetch(base + "/second")
assert meta["fetch"].get("refused") == "fetches_per_day" and not blocks, meta["fetch"]
assert count("/second") == seen, "a call over the ceiling made a request"
s.close()
PY

# With one browser named for every page, the page is asked for by that browser and by nothing else.
cat > "$work/fake-chrome.sh" <<EOF
#!/bin/sh
FAKE_CHROME_HTML='<html><head><title>Rendered</title></head><body><main><p>Text the browser wrote.</p></main></body></html>' exec python3 "$PWD/hack/acceptance/fake_chrome.py" "\$@"
EOF
chmod +x "$work/fake-chrome.sh"
if "$T" mcp -fetch -fetch-driver chrome -fetch-allow example.org < /dev/null > "$work/driver-allow.out" 2>&1; then echo "agent_attach: -fetch-driver started beside -fetch-allow"; exit 1; fi
grep -q "a browser cannot be held to a host list" "$work/driver-allow.out" || { echo "agent_attach: -fetch-driver beside -fetch-allow was refused for another reason"; cat "$work/driver-allow.out"; exit 1; }
TIDED_BROWSER="$work/fake-chrome.sh" python3 - "$T" "$work" "$base" <<'PY'
import sys
sys.path.insert(0, sys.argv[2])
from mcp import Server
T, work, base = sys.argv[1:4]
s = Server([T, "mcp", "-default-project", "notes", "-fetch", "-fetch-driver", "chrome"], work + "/empty", client="gate-driver")
meta, blocks = s.fetch(base + "/only-in-a-browser")
f = meta["fetch"]
assert (f["outcome"], f["driver"], f["next"]) == ("fetched", "chrome", "done"), f
assert "title: Rendered\n\nText the browser wrote." in blocks[0], blocks[0][:200]
with open(work + "/requests.log", encoding="utf-8") as log:
    assert "/only-in-a-browser" not in log.read(), "the page was fetched over HTTP as well"
s.close()
PY

echo "agent_attach: 3. tided agent install"
cat > "$work/proj/.mcp.json" <<'EOF'
{
  "mcpServers": {
    "other": {"command": "other-server", "env": {"TOKEN": "s3cret-value"}}
  }
}
EOF
mkdir -p "$work/proj/.claude"
cat > "$work/proj/.claude/settings.json" <<'EOF'
{
  "hooks": {
    "PostToolUse": [
      {"matcher": "Edit", "hooks": [{"type": "command", "command": "fmt --key s3cret-value"}]}
    ]
  }
}
EOF
cp "$work/proj/.mcp.json" "$work/mcp.before"
cp "$work/proj/.claude/settings.json" "$work/settings.before"
# One line per file of the project tree with its digest; backups are the installer's own additions.
tree_sum() { (cd "$work/proj" && find . -type f ! -name '*.tided-bak-*' | LC_ALL=C sort | while read -r f; do printf '%s ' "$f"; shasum -a 256 < "$f"; done); }

tree_sum > "$work/tree.before"
"$T" agent install all -scope project -dir "$work/proj" -hook -fetch -dry-run > "$work/dry.out"
tree_sum > "$work/tree.dry"
cmp -s "$work/tree.before" "$work/tree.dry" || { echo "agent_attach: a dry run changed the tree"; exit 1; }
[ -z "$(find "$work/proj" -name '*.tided-bak-*')" ] || { echo "agent_attach: a dry run left a backup"; exit 1; }
grep -q "dry run: nothing written" "$work/dry.out" || { echo "agent_attach: the dry run did not say so"; cat "$work/dry.out"; exit 1; }
if grep -q "s3cret-value" "$work/dry.out"; then echo "agent_attach: the diff shows a neighbouring entry"; cat "$work/dry.out"; exit 1; fi

"$T" agent install all -scope project -dir "$work/proj" -hook -default-project notes > "$work/install.out"
if grep -q "s3cret-value" "$work/install.out"; then echo "agent_attach: the diff shows a neighbouring entry"; exit 1; fi
python3 - "$work" "$T" <<'PY'
import json, os, sys
sys.path.insert(0, sys.argv[1])
from mcp import Server
work, T = sys.argv[1], sys.argv[2]
proj = work + "/proj"
raw = open(proj + "/.mcp.json", encoding="utf-8").read()
assert '    "other": {"command": "other-server", "env": {"TOKEN": "s3cret-value"}}\n' in raw, raw
doc = json.loads(raw)
entry = doc["mcpServers"]["tided"]
assert entry == {"command": T, "args": ["mcp", "-default-project", "notes"]}, entry
settings = open(proj + "/.claude/settings.json", encoding="utf-8").read()
assert '      {"matcher": "Edit", "hooks": [{"type": "command", "command": "fmt --key s3cret-value"}]}\n' in settings, settings
hooks = json.loads(settings)["hooks"]
for event in ("PostToolUse", "PostToolUseFailure"):
    group = hooks[event][0]
    assert group["matcher"] == "Bash" and [h["if"] for h in group["hooks"]] == ["Bash(curl *)", "Bash(wget *)"], group
    assert all(h["command"] == T + " agent hook" for h in group["hooks"]), group
anti = json.load(open(proj + "/.agents/mcp_config.json", encoding="utf-8"))
assert anti["mcpServers"]["tided"] == entry, anti
for d in (".claude/skills", ".agents/skills"):
    for name in ("tided-fetch", "tided-discover"):
        assert os.path.getsize("%s/%s/%s/SKILL.md" % (proj, d, name)) > 0
# The registration the installer wrote starts a working server.
s = Server([entry["command"]] + entry["args"], work + "/empty", client="gate-installed")
assert '"notes"' in s.init.get("instructions", "") and len(s.tools()) == 6
s.close()
PY
ls "$work/proj"/.mcp.json.tided-bak-* > /dev/null 2>&1 || { echo "agent_attach: no backup of .mcp.json"; exit 1; }
cmp -s "$work/mcp.before" "$(ls "$work/proj"/.mcp.json.tided-bak-* | head -1)" || { echo "agent_attach: the backup is not the file as it was"; exit 1; }

tree_sum > "$work/tree.installed"
"$T" agent install all -scope project -dir "$work/proj" -hook -default-project notes > "$work/second.out"
tree_sum > "$work/tree.second"
cmp -s "$work/tree.installed" "$work/tree.second" || { echo "agent_attach: a second install changed the tree"; exit 1; }
if grep -q "written" "$work/second.out"; then echo "agent_attach: a second install wrote something"; cat "$work/second.out"; exit 1; fi
"$T" agent status -scope project -dir "$work/proj" | grep -q "hook: present" || { echo "agent_attach: status does not show the hook"; exit 1; }

"$T" agent uninstall all -scope project -dir "$work/proj" > "$work/uninstall.out"
cmp -s "$work/mcp.before" "$work/proj/.mcp.json" || { echo "agent_attach: uninstall did not restore .mcp.json"; cat "$work/proj/.mcp.json"; exit 1; }
python3 - "$work" <<'PY'
import json, sys
work = sys.argv[1]
settings = json.load(open(work + "/proj/.claude/settings.json", encoding="utf-8"))
before = json.load(open(work + "/settings.before", encoding="utf-8"))
# The other program's hook is as it was; the array the installer created stays, empty.
assert settings["hooks"]["PostToolUse"] == before["hooks"]["PostToolUse"], settings
assert settings["hooks"].get("PostToolUseFailure") == [], settings
PY
[ ! -e "$work/proj/.claude/skills/tided-fetch" ] || { echo "agent_attach: uninstall left a skill"; exit 1; }
if "$T" agent status -scope project -dir "$work/proj" | grep -q "present"; then echo "agent_attach: status shows something after uninstall"; exit 1; fi

# User scope in a temporary home. Claude Code's registration goes through its own command, here a
# stand-in that records how it was called.
mkdir -p "$work/fakebin"
cat > "$work/fakebin/claude" <<EOF
#!/bin/sh
printf '%s\n' "\$*" >> "$work/claude.log"
EOF
chmod +x "$work/fakebin/claude"
HOME="$work/home" CLAUDE_CONFIG_DIR= CODEX_HOME= PATH="$work/fakebin:$PATH" "$T" agent install all -bin "$T" -fetch -fetch-allow "docs.example.org" > "$work/user.out"
grep -qx "mcp add --scope user tided -- $T mcp -fetch -fetch-allow docs.example.org" "$work/claude.log" || { echo "agent_attach: claude was not asked to register the server"; cat "$work/claude.log" "$work/user.out"; exit 1; }
[ ! -e "$work/home/.claude.json" ] || { echo "agent_attach: the installer wrote Claude Code's state file"; exit 1; }
grep -q '^\[mcp_servers.tided\]$' "$work/home/.codex/config.toml" || { echo "agent_attach: Codex registration missing"; exit 1; }
grep -q '"tided"' "$work/home/.gemini/config/mcp_config.json" || { echo "agent_attach: Antigravity registration missing"; exit 1; }
grep -q "outbound requests" "$work/user.out" || { echo "agent_attach: -fetch was installed without naming the outbound channel"; exit 1; }
# Codex's own `codex mcp add` puts a new server's tables after the last table of the file, here
# TIDED's. They are the other server's: an install with other arguments and the uninstall leave
# them as they are, and nothing printed repeats their values.
printf '\n[mcp_servers.other]\ncommand = "other"\n\n[mcp_servers.other.env]\nTOKEN = "s3cret-value"\n' >> "$work/home/.codex/config.toml"
HOME="$work/home" CLAUDE_CONFIG_DIR= CODEX_HOME= "$T" agent install codex -bin "$T" > "$work/codex-again.out"
grep -q '^args = \["mcp"\]$' "$work/home/.codex/config.toml" || { echo "agent_attach: the second Codex install did not rewrite its table"; cat "$work/home/.codex/config.toml"; exit 1; }
HOME="$work/home" CLAUDE_CONFIG_DIR= CODEX_HOME= PATH="$work/fakebin:$PATH" "$T" agent uninstall all > "$work/user-un.out"
printf '[mcp_servers.other]\ncommand = "other"\n\n[mcp_servers.other.env]\nTOKEN = "s3cret-value"\n' > "$work/codex.want"
cmp -s "$work/home/.codex/config.toml" "$work/codex.want" || { echo "agent_attach: uninstall did not leave the other Codex server as it was"; cat "$work/home/.codex/config.toml"; exit 1; }
if grep -q "s3cret-value" "$work/codex-again.out" "$work/user-un.out"; then echo "agent_attach: the installer printed another server's value"; exit 1; fi

echo "agent_attach: 4. rules and hook"
printf '# Project\n\nOur own rules.\n' > "$work/AGENTS.md"
"$T" agent rules -file "$work/AGENTS.md" > /dev/null
cp "$work/AGENTS.md" "$work/AGENTS.once"
"$T" agent rules -file "$work/AGENTS.md" | grep -q "unchanged" || { echo "agent_attach: rules written twice"; exit 1; }
cmp -s "$work/AGENTS.md" "$work/AGENTS.once" || { echo "agent_attach: a second rules run changed the file"; exit 1; }
[ "$(grep -c 'tided:begin' "$work/AGENTS.md")" = "1" ] || { echo "agent_attach: rules block count"; exit 1; }
head -3 "$work/AGENTS.md" | grep -q "Our own rules." || { echo "agent_attach: rules changed the file's own text"; exit 1; }
"$T" agent rules -file "$work/AGENTS.md" -remove > /dev/null
[ "$(cat "$work/AGENTS.md")" = "$(printf '# Project\n\nOur own rules.\n')" ] || { echo "agent_attach: rules -remove did not restore the file"; exit 1; }

hook_out=$(printf '%s' '{"hook_event_name":"PostToolUseFailure","tool_name":"Bash","tool_input":{"command":"curl -fsSL https://docs.example.org/guide"},"error":"Exit code 22"}' | "$T" agent hook)
printf '%s' "$hook_out" | python3 -c '
import json, sys
out = json.load(sys.stdin)["hookSpecificOutput"]
assert out["hookEventName"] == "PostToolUseFailure", out
assert "fetch https://docs.example.org/guide -auto" in out["additionalContext"], out
'
quiet=$(printf '%s' '{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"curl -s https://docs.example.org/guide"},"tool_response":{"stdout":"plain text of a page that arrived"}}' | "$T" agent hook)
[ -z "$quiet" ] || { echo "agent_attach: the hook spoke for a command that worked: $quiet"; exit 1; }
quiet=$(printf '%s' '{"hook_event_name":"PostToolUseFailure","tool_name":"Bash","tool_input":{"command":"curl -H \"Authorization: Bearer x\" https://docs.example.org/guide"},"error":"Exit code 22"}' | "$T" agent hook)
[ -z "$quiet" ] || { echo "agent_attach: the hook spoke for a request with a credential: $quiet"; exit 1; }

echo "agent_attach: PASS"
