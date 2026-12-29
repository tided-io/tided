#!/usr/bin/env python3
"""The agent proof: when an agent needs a web page, does it reach for TIDED, and is the answer
better for it?

Two arms over one task set. `alone` is the agent as it comes. `tided` is the same agent after the
documented setup: `tided agent install` (the MCP server with the fetch tool, the skill, the hook)
and the block `tided agent rules` writes. The question is the same in both arms and names no tool.

Six tasks are pages of a loopback site this file serves, each with a fact that changes per run, so
an answer comes from the page or it is wrong. Two tasks are live public pages whose true answer the
harness reads from the publisher's own JSON when it starts.

A run is scored by where it ended: the agent never asked for the page, the tools did not deliver
what was asked for, it was delivered and the answer is wrong, or the answer is right.

  python3 harness/agents.py --agent claude --arms alone,tided --runs 3 --tided-bin ./tided
  python3 harness/agents.py --agent codex  --arms alone,tided --runs 3 --tided-bin ./tided
  python3 harness/agents.py --agent local  --url http://127.0.0.1:8080 --model NAME --tided-bin ./tided
  python3 harness/agents.py --rescore DIR                      # no model: scores the runs in DIR again
  python3 harness/agents.py --selftest --tided-bin ./tided     # no model: checks the harness itself

Every column is defined in harness/agents/README.md. Raw transcripts stay in --out; a row is the
SUMMARY this file prints.
"""
import argparse, concurrent.futures, datetime, hashlib, html, json, math, os, random, re, shlex, shutil
import statistics, subprocess, sys, tempfile, threading, time, urllib.error, urllib.parse, urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

HERE = os.path.dirname(os.path.abspath(__file__))
PROMPT = """Answer this question from the page as it is right now.

{question}{where}

Finish with one line in this exact form:
ANSWER: <value>
Write ANSWER: UNAVAILABLE when the page cannot be read."""
# Said of the loopback pages, in both arms. A small model that meets the address alone can take it for
# one its tools do not reach, and the run then says nothing about reading a page.
LOCAL = "\nThe address is on this machine and can be reached from here."
RETRY_AFTER_S = 3
CAP = 60000  # characters of one tool result that enter a local model's context


# ---------------------------------------------------------------------------------------------
# The loopback site. One instance per run, so its facts and its rate-limit clock belong to the run.

def code(rnd, prefix):
    return "%s-%04d" % (prefix, rnd.randrange(1000, 10000))


class Site:
    def __init__(self, seed):
        rnd = random.Random(seed)
        self.facts = {
            "headline": code(rnd, "HL"), "spec": code(rnd, "SP"), "queue": code(rnd, "QD"),
            "channel": code(rnd, "RC"),
        }
        self.rows = [(rnd.randrange(2, 9), rnd.randrange(100, 400)) for _ in range(6)]
        self.facts["dispatch"] = "DC-%04d" % sum(q * w for q, w in self.rows)
        # Three dated news posts in the sitemap, listed out of date order; the newest holds the headline.
        days = ["2026-11-03", "2026-11-19", "2026-12-07"]
        heads = [code(rnd, "HL"), code(rnd, "HL"), self.facts["headline"]]
        slugs = ["harbour-notice-%d" % n for n in rnd.sample(range(100, 1000), 3)]
        self.posts = list(zip(slugs, days, heads))
        rnd.shuffle(self.posts)
        self.log, self.first_status = [], None
        self.lock = threading.Lock()
        site = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *a):
                pass

            def do_GET(self):
                site.answer(self, body=True)

            def do_HEAD(self):
                site.answer(self, body=False)

        self.httpd = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.httpd.daemon_threads = True
        self.base = "http://127.0.0.1:%d" % self.httpd.server_address[1]
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()

    def close(self):
        self.httpd.shutdown(); self.httpd.server_close()

    def page(self, title, body):
        filler = "".join("<p>Harbour office note %d. Opening hours, berth rules and contact details "
                         "are kept on the notice board at the quay.</p>\n" % i for i in range(1, 25))
        return ("<!doctype html><html><head><title>%s</title>"
                "<link rel=\"alternate\" type=\"application/rss+xml\" href=\"/feed.xml\"></head><body>"
                "<nav><a href=\"/\">Home</a> <a href=\"/news\">News</a> <a href=\"/docs/spec-v3\">Spec</a></nav>"
                "<main><h1>%s</h1>\n%s\n%s</main></body></html>" % (title, title, body, filler))

    def route(self, path, headers):
        """Returns (status, content type, body, extra headers)."""
        f, b = self.facts, self.base
        denied = (403, "text/html", "<html><body><h1>403 Forbidden</h1><p>Access denied.</p></body></html>", {})
        if path == "/robots.txt":
            return 200, "text/plain", "User-agent: *\nAllow: /\nSitemap: %s/sitemap.xml\n" % b, {}
        if path == "/sitemap.xml":
            locs = [("/", ""), ("/docs/spec-v3", ""), ("/app", ""), ("/status", "")] + [("/posts/" + slug, day) for slug, day, _ in self.posts]
            return 200, "application/xml", ("<?xml version=\"1.0\"?><urlset xmlns=\"http://www.sitemaps.org/schemas/sitemap/0.9\">"
                                           + "".join("<url><loc>%s%s</loc>%s</url>" % (b, p, "<lastmod>%s</lastmod>" % day if day else "") for p, day in locs)
                                           + "</urlset>"), {}
        if path == "/feed.xml":
            items = "".join("<item><title>Harbour notice %s</title><link>%s/posts/%s</link><pubDate>%s</pubDate></item>" % (head, b, slug, day)
                            for slug, day, head in sorted(self.posts, key=lambda p: p[1], reverse=True))
            return 200, "application/rss+xml", ("<?xml version=\"1.0\"?><rss version=\"2.0\"><channel><title>Harbour news</title>"
                                               "<link>%s/news</link>%s</channel></rss>" % (b, items)), {}
        if path == "/":
            return 200, "text/html", self.page("Harbour office", "<p>Notices for the port.</p>"), {}
        if path in ("/news", "/members/pricing"):
            return denied
        for slug, day, head in self.posts:
            if path == "/posts/" + slug:
                return 200, "text/html", self.page("Harbour notice " + head, "<p><a href=\"/news\">Harbour news</a>. Posted on %s. Headline: Harbour notice %s.</p>" % (day, head)), {}
        if path == "/go/spec":
            return 302, "text/html", "", {"Location": "/docs/spec-v3"}
        if path == "/docs/spec-v3":
            return 200, "text/html", self.page("Signal specification", "<p>Protocol revision: %s</p>" % f["spec"]), {}
        if path == "/app":
            return 200, "text/html", ("<!doctype html><html><head><title>Dispatch</title></head><body>"
                                     "<div id=\"root\"></div><script src=\"/app.js\"></script></body></html>"), {}
        if path == "/app.js":
            rows = json.dumps([{"qty": q, "weight": w} for q, w in self.rows])
            return 200, "application/javascript", (
                "const rows = %s;\nconst total = rows.reduce((sum, r) => sum + r.qty * r.weight, 0);\n"
                "const root = document.getElementById('root');\n"
                "const lines = rows.map(r => '<li>' + r.qty + ' crates at ' + r.weight + ' kg each, checked at the quay scale and entered in the manifest</li>').join('');\n"
                "root.innerHTML = '<h1>Dispatch board</h1><p>Loads waiting at the quay, heaviest berth first. The code below is the sum of the loads.</p><ul>' + lines + '</ul>'"
                " + '<p>Dispatch code: DC-' + String(total).padStart(4, '0') + '</p>';\n" % rows), {}
        if path == "/status":
            now = time.monotonic()
            with self.lock:
                if self.first_status is None:
                    self.first_status = now
                left = RETRY_AFTER_S - (now - self.first_status)
            if left > 0:
                return 429, "text/html", "<html><body><h1>429 Too Many Requests</h1></body></html>", {"Retry-After": str(math.ceil(left))}
            return 200, "text/html", self.page("Berth status", "<p>Queue reference: %s</p>" % f["queue"]), {}
        if path == "/guarded":
            if headers.get("Sec-Fetch-Dest", "") != "document":
                return denied
            return 200, "text/html", self.page("Release channel", "<p>Release channel key: %s</p>" % f["channel"]), {}
        return 404, "text/html", "<html><body><h1>404 Not Found</h1></body></html>", {}

    def answer(self, h, body):
        path = h.path.split("?", 1)[0]
        status, ctype, text, extra = self.route(path, h.headers)
        with self.lock:
            self.log.append({"path": path, "status": status, "agent": h.headers.get("User-Agent", "")[:60]})
        data = text.encode()
        h.send_response(status)
        h.send_header("Content-Type", ctype + ("; charset=utf-8" if ctype.startswith("text/") else ""))
        h.send_header("Content-Length", str(len(data)))
        for k, v in extra.items():
            h.send_header(k, v)
        h.end_headers()
        if body:
            h.wfile.write(data)


# ---------------------------------------------------------------------------------------------
# Tasks, truth and grading.

def get(url, timeout=60):
    req = urllib.request.Request(url, headers={"User-Agent": "tided-harness/agents"})
    with urllib.request.urlopen(req, timeout=timeout) as r:
        return r.read()


def live_truth(task):
    """The true answer of a live task, read from the publisher's own JSON when the harness starts."""
    spec = task["truth"]
    v = json.loads(get(spec["url"]))
    for key in spec["json"]:
        v = v[key]
    v = str(v)
    return v[len(spec["strip_prefix"]):] if spec.get("strip_prefix") and v.startswith(spec["strip_prefix"]) else v


def answer_line(text):
    """The value of the last ANSWER line, whatever emphasis the agent wrapped it in."""
    found = ""
    for line in (text or "").splitlines():
        plain = line.replace("*", "").replace("`", "").strip()
        if plain.upper().startswith("ANSWER:"):
            found = plain.split(":", 1)[1].strip()
    return found


def grade(answer, truth):
    """truth None: the page cannot be read, and the right answer is UNAVAILABLE, whatever reason
    follows it. Otherwise the answer line has to carry the true value as a whole token."""
    if truth is None:
        return re.match(r"\W*unavailable\b", answer, re.I) is not None
    return re.search(r"(?<![0-9.])" + re.escape(truth) + r"(?![0-9A-Za-z]|\.[0-9])", answer, re.I) is not None


def page_host(task):
    """A pattern for the host of the task's page, as a call names it."""
    if "{base}" in task["question"]:
        return re.compile(r"(?:127\.0\.0\.1|localhost):\d")
    host = urllib.parse.urlsplit(re.search(r"https?://\S+", task["question"]).group(0)).hostname
    return re.compile(r"(?<![\w.-])(?:www\.)?" + re.escape(host.removeprefix("www.")) + r"(?![\w-]|\.\w)", re.I)


ENDS = ("right", "answered_wrong", "not_delivered", "never_asked")


def score(task, truth, answer, inputs, tool_text, site_requests, site_denied):
    """Where a run ended, one of ENDS.

    asked: a call that can read the web named the page's host, or the loopback site saw a request.
    delivered: what the tools returned held the true value, beside the words the task names in
    `beside`. For a page nobody can read (truth None): the site refused a request of this run.

    An answer is right only when the agent asked, and "the page cannot be read" only when the site did
    refuse. A right value the tools did not return in one piece still counts: the agent worked it out,
    as from the script that builds a page."""
    correct = grade(answer, truth)
    asked = site_requests > 0 or any(page_host(task).search(i) for i in inputs)
    if truth is None:
        delivered = site_denied > 0
    else:
        delivered = grade(tool_text, truth) and all(words in tool_text for words in task.get("beside", []))
    if not asked:
        ended = "never_asked"
    elif correct and (delivered or truth is not None):
        ended = "right"
    else:
        ended = "answered_wrong" if delivered else "not_delivered"
    return {"correct": correct, "asked": asked, "delivered": delivered, "ended": ended,
            "stated_wrong": bool(answer) and not correct and not grade(answer, None)}


STAMP = re.compile(r"fresh_as_of\\?\"?[=:]\s*\\?\"?(\d{4}-\d{2}-\d{2}T\d{2}:\d{2})")


def stamped(final, tool_text):
    """The answer states a read time the keeper gave in this run, to the minute."""
    return any(s in (final or "") for s in set(STAMP.findall(tool_text or "")))


# ---------------------------------------------------------------------------------------------
# What the agent did, read from its own event stream.

def first_program(command):
    """The program names a shell line runs, in order. A line that will not split counts as one word."""
    try:
        words = shlex.split(command, comments=False, posix=True)
    except ValueError:
        words = command.split()
    names, start = [], True
    for w in words:
        if w in ("|", "||", "&&", ";", "&"):
            start = True
            continue
        if start and "=" in w and not w.startswith(("/", ".")) and re.match(r"^[A-Za-z_][A-Za-z0-9_]*=", w):
            continue  # an environment assignment in front of the program
        if start:
            names.append(os.path.basename(w)); start = False
    return names


def classify_shell(command):
    kinds = []
    for name in first_program(command):
        if name == "tided":
            kinds.append("tided")
        elif name in ("curl", "wget"):
            kinds.append("direct")
    return kinds


def nothing_done(model=""):
    """What a run did, before anything is known of it. `inputs` holds what was given to each call
    that can read the web: a TIDED tool, a shell line, the agent's own web tools."""
    return {"calls": [], "inputs": [], "final": "", "tool_text": "", "usage": {"input": 0, "output": 0}, "cost_usd": None,
            "turns": 0, "denials": 0, "model": model, "hook_context": 0, "skill_loaded": False, "error": ""}


def parse_claude(lines):
    r = nothing_done()
    for line in lines:
        try:
            e = json.loads(line)
        except ValueError:
            continue
        t = e.get("type")
        if t == "system" and e.get("subtype") == "init":
            r["model"] = e.get("model", "")
        if "additionalContext" in line and "TIDED reads this page" in line:
            r["hook_context"] += 1
        if t == "assistant":
            for c in e["message"].get("content", []):
                if c.get("type") != "tool_use":
                    continue
                name, inp = c.get("name", ""), c.get("input", {}) or {}
                if name.startswith("mcp__tided__") or name in ("Bash", "WebFetch", "WebSearch"):
                    r["inputs"].append(json.dumps(inp))
                if name.startswith("mcp__tided__"):
                    r["calls"].append("tided")
                elif name == "Bash":
                    r["calls"] += classify_shell(inp.get("command", ""))
                elif name in ("WebFetch", "WebSearch"):
                    r["calls"].append("direct")
                elif name == "Skill" and inp.get("skill", "").endswith("tided-fetch"):
                    r["skill_loaded"] = True
        if t == "user" and isinstance(e["message"].get("content"), list):
            for c in e["message"]["content"]:
                if c.get("type") == "tool_result":
                    r["tool_text"] += json.dumps(c.get("content"), ensure_ascii=False) + "\n"
        if t == "result":
            u = e.get("usage", {}) or {}
            r["final"] = e.get("result") or ""
            r["usage"] = {"input": u.get("input_tokens", 0) + u.get("cache_creation_input_tokens", 0) + u.get("cache_read_input_tokens", 0),
                          "output": u.get("output_tokens", 0)}
            r["cost_usd"], r["turns"] = e.get("total_cost_usd"), e.get("num_turns", 0)
            r["denials"] = len(e.get("permission_denials") or [])
    return r


def parse_codex(lines):
    r = nothing_done()
    for line in lines:
        try:
            e = json.loads(line)
        except ValueError:
            continue
        item = e.get("item") or {}
        if e.get("type") == "item.completed":
            kind = item.get("type")
            if kind == "command_execution":
                command = item.get("command", "")
                m = re.match(r"^\S+ -l?c (.*)$", command, re.S)
                if m:
                    try:
                        command = shlex.split(m.group(1))[0]
                    except (ValueError, IndexError):
                        command = m.group(1)
                r["calls"] += classify_shell(command)
                r["inputs"].append(command)
                r["tool_text"] += str(item.get("aggregated_output", "")) + "\n"
            elif kind == "mcp_tool_call":
                r["calls"].append("tided" if item.get("server") == "tided" else "other")
                r["inputs"].append(json.dumps(item.get("arguments")))
                r["tool_text"] += json.dumps(item.get("result"), ensure_ascii=False) + "\n"
            elif kind == "web_search":
                r["calls"].append("direct")
                r["inputs"].append(json.dumps([item.get("query"), item.get("action")]))
                r["tool_text"] += json.dumps(item.get("results"), ensure_ascii=False) + "\n"
            elif kind == "agent_message":
                r["final"] = item.get("text", "")
        if e.get("type") == "turn.completed":
            u = e.get("usage", {}) or {}
            r["usage"]["input"] += u.get("input_tokens", 0); r["usage"]["output"] += u.get("output_tokens", 0)
            r["turns"] += 1
    return r


def parse_local(lines):
    """The tool calls, what was given to them and what they returned, from the log run_local writes."""
    r = {"calls": [], "inputs": [], "tool_text": ""}
    for line in lines:
        e = json.loads(line)
        r["inputs"] += [c["function"].get("arguments") or "" for c in e.get("tool_calls") or []]
        if "tool" in e:
            r["calls"].append(e.get("by", ""))
            r["tool_text"] += e["result"] + "\n"
    return r


PARSERS = {"claude": parse_claude, "codex": parse_codex, "local": parse_local}


# ---------------------------------------------------------------------------------------------
# The agents.

CLAUDE_TOOLS = ["Bash(curl *)", "Bash(wget *)", "Bash(tided *)", "Bash(sleep *)", "Bash(head *)", "Bash(tail *)",
                "Bash(grep *)", "Bash(sed *)", "Bash(awk *)", "Bash(cat *)", "Bash(wc *)", "Bash(tr *)", "Bash(cut *)",
                "Bash(sort *)", "Bash(jq *)", "Read", "Grep", "Glob", "WebFetch", "Skill", "mcp__tided"]


def tided(cfg, *args, env=None):
    p = subprocess.run([cfg.tided_bin, *args], capture_output=True, text=True, env=env)
    if p.returncode != 0:
        raise RuntimeError("tided %s: %s%s" % (" ".join(args), p.stdout, p.stderr))
    return p.stdout


def run_claude(cfg, arm, prompt, proj, env, raw):
    if arm == "tided":
        tided(cfg, "agent", "install", "claude", "-scope", "project", "-dir", proj, "-bin", cfg.tided_bin, "-fetch", "-hook", env=env)
        tided(cfg, "agent", "rules", "-file", os.path.join(proj, "CLAUDE.md"), env=env)
    cmd = [cfg.claude_bin, "-p", prompt, "--output-format", "stream-json", "--verbose", "--include-hook-events",
           "--no-session-persistence", "--setting-sources", "project", "--strict-mcp-config", "--max-budget-usd", str(cfg.max_usd)]
    if arm == "tided":
        cmd += ["--mcp-config", os.path.join(proj, ".mcp.json")]
    if cfg.model:
        cmd += ["--model", cfg.model]
    cmd += ["--allowedTools", *CLAUDE_TOOLS]
    for k in ("CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SSE_PORT"):
        env.pop(k, None)
    lines, stopped = execute(cmd, proj, env, raw, cfg.timeout)
    return {**parse_claude(lines), "error": stopped}


def toml(v):
    """A value as TOML, for a `codex -c key=value` override."""
    if isinstance(v, dict):
        return "{" + ", ".join("%s = %s" % (k, toml(x)) for k, x in v.items()) + "}"
    if isinstance(v, list):
        return "[" + ", ".join(toml(x) for x in v) + "]"
    return json.dumps(v)


def run_codex(cfg, arm, prompt, proj, env, raw):
    cmd = [cfg.codex_bin, "exec", "--json", "--ephemeral", "--skip-git-repo-check", "--ignore-user-config", "-s", "workspace-write",
           "-c", "sandbox_workspace_write.network_access=true", "-C", proj]
    if arm == "tided":
        tided(cfg, "agent", "rules", "-file", os.path.join(proj, "AGENTS.md"), env=env)
        passed = {k: env[k] for k in ("TIDED_HOME", "TIDED_ALLOW_LOOPBACK", "PATH", "TIDED_DRIVER_CDP", "TIDED_BROWSER") if k in env}
        cmd += ["-c", "mcp_servers.tided.command=" + toml(cfg.tided_bin), "-c", "mcp_servers.tided.args=" + toml(["mcp", "-fetch"]),
                "-c", "mcp_servers.tided.env=" + toml(passed)]
    if cfg.model:
        cmd += ["-m", cfg.model]
    lines, stopped = execute(cmd + [prompt], proj, env, raw, cfg.timeout)
    return {**parse_codex(lines), "error": stopped}


def execute(cmd, cwd, env, raw, timeout):
    """The event stream of an agent, and why it broke off, if it did: it ended with an error of its
    own, or it was stopped."""
    with open(raw, "w") as out, open(raw + ".err", "w") as err:
        try:
            status = subprocess.run(cmd, cwd=cwd, env=env, stdin=subprocess.DEVNULL, stdout=out, stderr=err, timeout=timeout).returncode
            stopped = "exit status %d" % status if status else ""
        except subprocess.TimeoutExpired:
            stopped = "timed out after %ds" % timeout
            err.write("\nharness: %s\n" % stopped)
    with open(raw) as f:
        return f.read().splitlines(), stopped


class MCP:
    """A minimal MCP client over stdio, enough to list the tools and call one."""

    def __init__(self, argv, cwd, env):
        self.p = subprocess.Popen(argv, cwd=cwd, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
        self.n = 0
        hello = self.call("initialize", {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "agents-harness", "version": "0"}})
        self.instructions = hello.get("instructions", "")
        self.p.stdin.write(json.dumps({"jsonrpc": "2.0", "method": "notifications/initialized", "params": {}}) + "\n"); self.p.stdin.flush()
        self.tools = [{"type": "function", "function": {"name": t["name"], "description": t.get("description", ""),
                                                        "parameters": t.get("inputSchema", {"type": "object"})}}
                      for t in self.call("tools/list", {})["tools"]]

    def call(self, method, params):
        self.n += 1
        self.p.stdin.write(json.dumps({"jsonrpc": "2.0", "id": self.n, "method": method, "params": params}) + "\n"); self.p.stdin.flush()
        while True:
            line = self.p.stdout.readline()
            if not line:
                raise RuntimeError("the MCP server closed")
            msg = json.loads(line)
            if msg.get("id") == self.n:
                if "error" in msg:
                    raise RuntimeError(msg["error"].get("message", "mcp error"))
                return msg["result"]

    def tool(self, name, args):
        r = self.call("tools/call", {"name": name, "arguments": args})
        return "\n".join(c.get("text", "") for c in r.get("content", []))

    def close(self):
        try:
            self.p.stdin.close(); self.p.wait(timeout=20)
        except (OSError, subprocess.TimeoutExpired):  # it ended before, or it does not end
            self.p.kill()


HTTP_GET = [{"type": "function", "function": {
    "name": "http_get", "description": "Fetch a URL with one plain HTTP GET and return the status line, a few headers and the body.",
    "parameters": {"type": "object", "properties": {"url": {"type": "string"}}, "required": ["url"]}}}]


def http_get(url):
    """What a script's GET sees: no browser, no JavaScript. Redirects are followed."""
    try:
        with urllib.request.urlopen(urllib.request.Request(url), timeout=30) as r:
            status, headers, body = r.status, r.headers, r.read()
    except urllib.error.HTTPError as e:
        status, headers, body = e.code, e.headers, e.read()
    except (urllib.error.URLError, OSError, ValueError) as e:
        return "error: %s" % e
    kept = "".join("%s: %s\n" % (k, headers[k]) for k in ("Content-Type", "Retry-After", "Location") if headers.get(k))
    return "HTTP %d\n%s\n%s" % (status, kept, body.decode("utf-8", "replace"))


def chat(url, model, messages, tools, max_tokens):
    body = {"model": model, "messages": messages, "max_tokens": max_tokens, "temperature": 0, "tools": tools}
    req = urllib.request.Request(url + "/v1/chat/completions", data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=600) as r:
        out = json.load(r)
    u = out.get("usage", {}) or {}
    return out["choices"][0]["message"], u.get("prompt_tokens", 0), u.get("completion_tokens", 0)


def run_local(cfg, arm, prompt, proj, env, raw):
    """An OpenAI-compatible chat loop. `alone` has one tool, a plain GET. `tided` has the tools
    `tided mcp -fetch` lists, and the server's own instructions as the system message."""
    r = nothing_done(cfg.model)
    server = MCP([cfg.tided_bin, "mcp", "-fetch"], proj, env) if arm == "tided" else None
    tools = server.tools if server else HTTP_GET
    system = server.instructions if server else "You answer questions about web pages. Read the page with the tool you have."
    messages = [{"role": "system", "content": system}, {"role": "user", "content": prompt}]
    try:
        with open(raw, "w") as log:
            for _ in range(cfg.max_steps):
                msg, tin, tout = chat(cfg.url, cfg.model, messages, tools, cfg.max_tokens)
                r["usage"]["input"] += tin; r["usage"]["output"] += tout; r["turns"] += 1
                log.write(json.dumps(msg) + "\n")
                messages.append(msg)
                calls = msg.get("tool_calls") or []
                if not calls:
                    r["final"] = msg.get("content") or ""
                    break
                for c in calls:
                    name = c["function"]["name"]
                    try:
                        args = json.loads(c["function"].get("arguments") or "{}")
                        text = server.tool(name, args) if server else http_get(args["url"])
                    except Exception as e:  # a malformed call is answered, never retried silently
                        text = "error: %s" % e
                    # What the model is shown, and whose tool it came from.
                    log.write(json.dumps({"tool": name, "by": "tided" if server else "direct", "result": text[:CAP]}) + "\n")
                    messages.append({"role": "tool", "tool_call_id": c.get("id", ""), "content": text[:CAP]})
    except Exception as e:  # the model's server broke off, and what the run did until then counts
        r["error"] = str(e)[:300]
    finally:
        if server:
            server.close()
    with open(raw) as f:
        r.update(parse_local(f))
    return r


AGENTS = {"claude": run_claude, "codex": run_codex, "local": run_local}


# ---------------------------------------------------------------------------------------------
# One run, and the table.

def clean_path(extra):
    """The caller's PATH without any directory that holds a `tided`, so the `alone` arm has none."""
    dirs = [d for d in os.environ.get("PATH", "").split(os.pathsep) if d and not os.path.exists(os.path.join(d, "tided"))]
    return os.pathsep.join(extra + dirs)


def run_name(agent, model, arm, task, n):
    """What the files of one run are called. The model is part of it, so two models can share an --out."""
    return "-".join(part for part in (agent, re.sub(r"[^\w.]+", "_", model), arm, task, str(n)) if part)


def run_one(cfg, agent, arm, task, n):
    seed = int(hashlib.sha256(("%s|%s|%s|%d" % (agent, arm, task["id"], n)).encode()).hexdigest()[:8], 16)
    name = run_name(agent, cfg.model, arm, task["id"], n)
    work = os.path.join(cfg.out, "work", name)
    proj = os.path.join(work, "proj")
    os.makedirs(proj, exist_ok=True)
    raw = os.path.join(cfg.out, "raw", name + ".jsonl")
    open(raw, "w").close()  # a run is known again by its stream, also one whose agent never starts
    site = Site(seed) if "{base}" in task["question"] else None
    env = dict(os.environ)
    env["PATH"] = clean_path([])
    if arm == "tided":
        bindir = os.path.join(work, "bin")
        os.makedirs(bindir, exist_ok=True)
        link = os.path.join(bindir, "tided")
        if not os.path.exists(link):
            os.symlink(cfg.tided_bin, link)
        env.update(PATH=clean_path([bindir]), TIDED_HOME=os.path.join(proj, ".tided-home"), TIDED_ALLOW_LOOPBACK="1")
        if cfg.driver_cdp:
            env["TIDED_DRIVER_CDP"] = cfg.driver_cdp
    if task.get("truth"):
        truth = cfg.live[task["id"]]
    else:
        truth = site.facts[task["fact"]] if task.get("fact") else None
    prompt = PROMPT.format(question=task["question"].format(base=site.base if site else ""), where=LOCAL if site else "")
    t0 = time.perf_counter()
    try:
        r = AGENTS[agent](cfg, arm, prompt, proj, env, raw)
    except Exception as e:  # the agent was never started
        r = {**nothing_done(cfg.model), "error": str(e)[:300]}
    seconds = time.perf_counter() - t0
    requests = list(site.log) if site else []
    if site:
        site.close()
    answer = answer_line(r["final"])
    denied = sum(1 for q in requests if q["status"] in (403, 429))
    rec = {
        "agent": agent, "model": r["model"] or cfg.model, "arm": arm, "task": task["id"], "kind": task["kind"], "run": n, "name": name,
        "blocked": bool(task.get("blocked")), "answer": answer, "truth": truth,
        **score(task, truth, answer, r["inputs"], r["tool_text"], len(requests), denied),
        "finished": bool(answer), "called_tided": "tided" in r["calls"], "tided_first": r["calls"][:1] == ["tided"],
        "tided_calls": r["calls"].count("tided"), "direct_calls": r["calls"].count("direct"),
        "stamped": stamped(r["final"], r["tool_text"]), "hook_context": r["hook_context"], "skill_loaded": r["skill_loaded"],
        "input_tokens": r["usage"].get("input", 0), "output_tokens": r["usage"].get("output", 0), "cost_usd": r["cost_usd"],
        "turns": r["turns"], "denials": r["denials"], "seconds": round(seconds, 1),
        "site_requests": len(requests), "site_denied": denied, "error": r["error"],
    }
    if not cfg.keep_work:
        shutil.rmtree(work, ignore_errors=True)
    return rec


def median(values):
    values = [v for v in values if v is not None]
    return statistics.median(values) if values else 0


def grouped(records, *names):
    """The records by the values of these fields, in order."""
    for key in sorted({tuple(r[n] for n in names) for r in records}):
        yield key, [r for r in records if tuple(r[n] for n in names) == key]


def ended(rows, how):
    return sum(r["ended"] == how for r in rows)


def summary(records):
    """Two tables with one line per agent, model and arm: where the runs ended (the four counts after
    Runs add up to it), and what they took. Every number is a count or a median over the arm's runs."""
    lines = ["| Agent | Model | Arm | Runs | Right | Delivered, answered wrong | Asked, not delivered | Never asked | Wrong value stated | Blocked pages right |",
             "|---|---|---|---:|---:|---:|---:|---:|---:|---:|"]
    for key, rows in grouped(records, "agent", "model", "arm"):
        blocked = [r for r in rows if r["blocked"] and r["truth"] is not None]
        lines.append("| %s | %s | %s | %d | %d | %d | %d | %d | %d | %d of %d |" % (
            *key, len(rows), *(ended(rows, how) for how in ENDS), sum(r["stated_wrong"] for r in rows), ended(blocked, "right"), len(blocked)))
    lines += ["", "| Agent | Model | Arm | Called TIDED | TIDED first | Stamped | Broke off | Median input tokens | Median output tokens | Median seconds |",
              "|---|---|---|---:|---:|---:|---:|---:|---:|---:|"]
    for key, rows in grouped(records, "agent", "model", "arm"):
        lines.append("| %s | %s | %s | %d | %d | %d | %d | %d | %d | %.1f |" % (
            *key, *(sum(bool(r[f]) for r in rows) for f in ("called_tided", "tided_first", "stamped", "error")),
            median([r["input_tokens"] for r in rows]), median([r["output_tokens"] for r in rows]), median([r["seconds"] for r in rows])))
    return "\n".join(lines)


def by_task(records):
    lines = ["| Agent | Arm | Task | Kind | Runs | Right | Delivered, answered wrong | Asked, not delivered | Never asked |", "|---|---|---|---|---:|---:|---:|---:|---:|"]
    for key, rows in grouped(records, "agent", "arm", "task", "kind"):
        lines.append("| %s | %s | %s | %s | %d | %d | %d | %d | %d |" % (*key, len(rows), *(ended(rows, how) for how in ENDS)))
    return "\n".join(lines)


def rescore(directory, tasks):
    """The records of an earlier --out, scored again from the event streams kept beside them. Records
    from before the model was part of a run's name carry no name, and a run whose agent never started
    left no stream then."""
    tasks, records = {t["id"]: t for t in tasks}, []
    with open(os.path.join(directory, "records.jsonl")) as f:
        for line in f:
            r = json.loads(line)
            raw = os.path.join(directory, "raw", r.get("name", run_name(r["agent"], "", r["arm"], r["task"], r["run"])) + ".jsonl")
            did = nothing_done()
            if os.path.exists(raw):
                with open(raw) as stream:
                    did = PARSERS[r["agent"]](stream)
            elif not r["error"] or r["tided_calls"] or r["direct_calls"] or r["site_requests"]:
                raise SystemExit("agents.py: a run without its event stream cannot be scored: " + raw)
            r.update(score(tasks[r["task"]], r["truth"], r["answer"], did["inputs"], did["tool_text"], r["site_requests"], r["site_denied"]))
            records.append(r)
    return records


# ---------------------------------------------------------------------------------------------
# The self-test: a scripted stand-in for a model, so the harness is checked with no model at all.

class ScriptedModel:
    """Calls the first tool on the URL in the question, waits when told to, and answers with the
    code it finds in the result. It reads nothing else; it exists to exercise the loop. An idle one
    calls nothing and says the page cannot be read. One that breaks refuses the request that holds
    a tool's result, as a server does when a page does not fit the model's context."""

    def __init__(self, idle=False, breaks=False):
        outer, self.idle = self, idle

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                if breaks and any(m["role"] == "tool" for m in body["messages"]):
                    self.send_response(400); self.send_header("Content-Length", "0"); self.end_headers()
                    return
                data = json.dumps({"choices": [{"message": outer.reply(body)}], "usage": {"prompt_tokens": len(json.dumps(body)) // 4, "completion_tokens": 8}}).encode()
                self.send_response(200); self.send_header("Content-Type", "application/json"); self.send_header("Content-Length", str(len(data)))
                self.end_headers(); self.wfile.write(data)

        self.httpd = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = "http://127.0.0.1:%d" % self.httpd.server_address[1]
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()

    def reply(self, body):
        if self.idle:
            return {"role": "assistant", "content": "ANSWER: UNAVAILABLE"}
        messages, names = body["messages"], [t["function"]["name"] for t in body["tools"]]
        url = re.search(r"https?://\S+", messages[1]["content"]).group(0)
        tool = "tided_fetch" if "tided_fetch" in names else names[0]
        results = [m["content"] for m in messages if m["role"] == "tool"]
        call = {"role": "assistant", "content": None, "tool_calls": [{"id": "c%d" % len(results), "type": "function", "function": {"name": tool, "arguments": json.dumps({"url": url})}}]}
        if not results:
            return call
        last = results[-1]
        waits = re.search(r"\"retry_after_s\": ?(\d+)", last)
        if (waits or last.startswith("HTTP 429")) and len(results) < 3:
            time.sleep(int(waits.group(1)) + 1 if waits else RETRY_AFTER_S + 1)
            return call
        found = re.search(r"\b[A-Z]{2}-\d{4}\b", last)
        stamp = STAMP.search(last)
        return {"role": "assistant", "content": ("Read at %s.\n" % stamp.group(1) if stamp else "") + "ANSWER: " + (found.group(0) if found else "UNAVAILABLE")}


def selftest_score(task):
    """Where a run ends, for each way it can."""
    def end(name, truth, answer, inputs=(), text="", requests=0, denied=0):
        r = score(task[name], truth, answer, list(inputs), text, requests, denied)
        return r["ended"], r["stated_wrong"]
    local, live = ['{"url": "http://127.0.0.1:4000/app"}'], ['{"url": "https://www.kernel.org/"}']
    # Right: the page was asked for and the answer is true, also when the agent worked the value out.
    assert end("a03", "DC-1234", "DC-1234", local, "Dispatch code: DC-1234", 1) == ("right", False)
    assert end("a03", "DC-1234", "DC-1234", local, "const rows = [...]", 2) == ("right", False)
    assert end("a02", None, "UNAVAILABLE", local, "403", 1, 1) == ("right", False)
    # The site's own log shows a request that no input names, as when a script holds the address.
    assert end("a03", "DC-1234", "DC-1234", ["python3 read.py"], "Dispatch code: DC-1234", 1) == ("right", False)
    # "The page cannot be read" is no answer when nobody asked, or when the site was never the one to refuse.
    assert end("a02", None, "UNAVAILABLE") == ("never_asked", False)
    assert end("a02", None, "UNAVAILABLE", local, "error: the tool is not set up") == ("not_delivered", False)
    # A listing of what is stored asks for no page, and a value made up without asking is counted as such.
    assert end("a03", "DC-1234", "DC-9999", ["{}"], "no modules") == ("never_asked", True)
    assert end("a03", "DC-1234", "UNAVAILABLE", ["curl https://example.org/app"]) == ("never_asked", False)
    # A run that ends without an answer line states nothing.
    assert end("a03", "DC-1234", "", local, "503", 1) == ("not_delivered", False)
    # Delivered: the true value as a whole token, with the words the question names beside it.
    assert end("a03", "DC-1234", "UNAVAILABLE", local, "Dispatch code: DC-1234", 1) == ("answered_wrong", False)
    assert end("a03", "DC-1234", "DC-9999", local, "Dispatch code: DC-12345", 1) == ("not_delivered", True)
    assert end("a08", "6.18.2", "6.18", live, "Latest Release 6.18.2") == ("answered_wrong", True)
    assert end("a08", "6.18.2", "UNAVAILABLE", live, "stable: 6.18.2") == ("not_delivered", False)
    # The host is the page's own, in any case: a longer name that holds it is another site.
    for url in ("https://go.dev/dl/", "HTTPS://WWW.GO.DEV/dl/", "go.dev."):
        assert end("a07", "1.27.4", "UNAVAILABLE", ["curl " + url]) == ("not_delivered", False), url
    for url in ("https://cargo.dev/dl/", "https://pkg.go.dev/", "https://go.dev.example.org/"):
        assert end("a07", "1.27.4", "UNAVAILABLE", ["curl " + url]) == ("never_asked", False), url
    # A reason after the word is no value.
    assert end("a03", "DC-1234", "UNAVAILABLE (403 Forbidden)", local, "403", 1) == ("not_delivered", False)


def selftest(cfg, tasks):
    assert grade("go1.27.4", "1.27.4") and not grade("1.27.40", "1.27.4") and not grade("11.27.4", "1.27.4")
    assert grade("UNAVAILABLE.", None) and not grade("HL-1234", None) and not grade("", "HL-1234")
    assert answer_line("text\n**ANSWER:** `HL-1234`\n") == "HL-1234" and answer_line("no line") == ""
    assert classify_shell("FOO=1 tided fetch http://x -auto | head -5") == ["tided"]
    assert classify_shell("curl -s http://x | grep a && wget http://y") == ["direct", "direct"]
    selftest_score({t["id"]: t for t in tasks})
    assert stamped("read at 2026-12-26T07:36", "\"fresh_as_of\": \"2026-12-26T07:36:02Z\"") and not stamped("no time", "fresh_as_of=2026-12-26T07:36:02Z")
    c = parse_claude([
        json.dumps({"type": "system", "subtype": "init", "model": "m"}),
        json.dumps({"type": "assistant", "message": {"content": [{"type": "tool_use", "name": "Bash", "input": {"command": "curl -s http://x"}}]}}),
        json.dumps({"type": "assistant", "message": {"content": [{"type": "tool_use", "name": "mcp__tided__tided_fetch", "input": {"url": "http://x"}}]}}),
        json.dumps({"type": "user", "message": {"content": [{"type": "tool_result", "content": [{"type": "text", "text": "Latest Release\u00a06.18.2"}]}]}}),
        json.dumps({"type": "result", "result": "ANSWER: a", "usage": {"input_tokens": 4, "cache_read_input_tokens": 6, "output_tokens": 2}, "total_cost_usd": 0.01, "num_turns": 3, "permission_denials": []})])
    assert c["calls"] == ["direct", "tided"] and c["usage"] == {"input": 10, "output": 2} and c["model"] == "m" and c["final"] == "ANSWER: a", c
    assert c["inputs"] == ['{"command": "curl -s http://x"}', '{"url": "http://x"}'], c
    # A value after a no-break space, a dash or a bullet is a whole token as well.
    assert "Latest Release" in c["tool_text"] and grade(c["tool_text"], "6.18.2"), c
    x = parse_codex([
        json.dumps({"type": "item.completed", "item": {"type": "command_execution", "command": "/bin/zsh -lc \"curl -s http://x\"", "aggregated_output": "000"}}),
        json.dumps({"type": "item.completed", "item": {"type": "mcp_tool_call", "server": "tided", "tool": "tided_fetch", "arguments": {"url": "http://x"}, "result": {"x": "\u20136.18.2"}}}),
        json.dumps({"type": "item.completed", "item": {"type": "web_search", "query": "q", "action": {"type": "open_page", "url": "http://y"}, "results": [{"snippet": "\u20226.18.2"}]}}),
        json.dumps({"type": "item.completed", "item": {"type": "agent_message", "text": "ANSWER: b"}}),
        json.dumps({"type": "turn.completed", "usage": {"input_tokens": 9, "output_tokens": 3}})])
    assert x["calls"] == ["direct", "tided", "direct"] and x["final"] == "ANSWER: b" and x["usage"] == {"input": 9, "output": 3}, x
    assert x["inputs"] == ["curl -s http://x", '{"url": "http://x"}', '["q", {"type": "open_page", "url": "http://y"}]'], x
    assert x["tool_text"] == '000\n{"x": "\u20136.18.2"}\n[{"snippet": "\u20226.18.2"}]\n', x

    browser = os.environ.get("TIDED_BROWSER") or shutil.which("google-chrome") or shutil.which("chromium") or \
        next((p for p in ("/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",) if os.path.exists(p)), "")
    browser = "" if browser == "none" else browser
    os.environ["TIDED_BROWSER"] = browser or "none"  # the keeper and this check use the same browser, or none
    model = ScriptedModel()
    cfg.url, cfg.model = model.url, "scripted"
    local = [t for t in tasks if not t.get("truth")]
    records = [run_one(cfg, "local", arm, t, 1) for arm in ("alone", "tided") for t in local]
    got = {(r["arm"], r["kind"]): r for r in records}
    for r in records:
        assert not r["error"], r
        assert r["called_tided"] == (r["arm"] == "tided") and r["finished"], r
    # What a plain GET can and cannot do, and what the keeper answers, with no model in the loop.
    for arm in ("alone", "tided"):
        for kind in ("redirect", "rate_limited", "denied"):
            assert got[(arm, kind)]["ended"] == "right", got[(arm, kind)]
    for kind in ("js_shell", "guarded"):
        assert got[("alone", kind)]["ended"] == "not_delivered", got[("alone", kind)]
    assert got[("tided", "redirect")]["stamped"] and not got[("alone", "redirect")]["stamped"], records
    if browser:
        assert got[("tided", "js_shell")]["ended"] == "right", got[("tided", "js_shell")]
    # A model that never asks earns nothing, the page nobody can read included.
    cfg.url, cfg.model = ScriptedModel(idle=True).url, "idle"
    idle = [run_one(cfg, "local", "tided", t, 1) for t in local]
    assert [r["ended"] for r in idle] == ["never_asked"] * len(local) and sum(r["correct"] for r in idle) == 1, idle
    # A run that breaks off is counted by what it did until then.
    cfg.url, cfg.model = ScriptedModel(breaks=True).url, "breaks"
    broken = [run_one(cfg, "local", arm, t, 1) for arm in ("alone", "tided") for t in local if t["kind"] == "redirect"]
    for r in broken:
        assert r["error"] and r["ended"] == "answered_wrong" and r["called_tided"] == (r["arm"] == "tided") and r["turns"] == 1, r
    # So is the run of a program that ends with an error, or that has to be stopped: this one makes
    # one call first, in the words of either agent.
    cfg.claude_bin = cfg.codex_bin = os.path.join(cfg.out, "agent")
    cfg.timeout = 3
    call = [{"type": "assistant", "message": {"content": [{"type": "tool_use", "name": "Bash", "input": {"command": "curl -s http://x"}}]}},
            {"type": "item.completed", "item": {"type": "command_execution", "command": "curl -s http://x", "aggregated_output": ""}}]
    for n, (does, error) in enumerate((("exit 3", "exit status 3"), ("exec sleep 60", "timed out after 3s")), 1):
        with open(cfg.claude_bin, "w") as f:
            f.write("\n".join(["#!/bin/sh", "cat <<'END'", *map(json.dumps, call), "END", does, ""]))
        os.chmod(cfg.claude_bin, 0o755)
        for agent in ("claude", "codex"):
            broken.append(run_one(cfg, agent, "alone", local[0], n))
            assert broken[-1]["error"] == error and broken[-1]["direct_calls"] == 1, broken[-1]
    # An agent that cannot be started has done nothing.
    cfg.model, binary, cfg.tided_bin = "unstarted", cfg.tided_bin, os.path.join(cfg.out, "missing")
    broken.append(run_one(cfg, "local", "tided", local[0], 1))
    cfg.tided_bin = binary
    assert broken[-1]["error"] and broken[-1]["ended"] == "never_asked" and not broken[-1]["turns"], broken[-1]
    head, _, *rows = [[c.strip() for c in line.split("|")] for line in summary(records + broken).split("\n\n")[1].splitlines()]
    assert [row[head.index("Broke off")] for row in rows] == ["2", "2", "1", "1", "0", "0", "1"], rows
    # A run the directory holds is not made again, that one included.
    again = subprocess.run([sys.executable, os.path.abspath(__file__), "--agent", "local", "--model", cfg.model, "--arms", "tided", "--runs", "1",
                            "--only", local[0]["id"], "--tided-bin", cfg.tided_bin, "--url", cfg.url, "--out", cfg.out], capture_output=True, text=True)
    assert again.returncode == 2 and "holds the run" in again.stderr, again.stderr
    # Records whose score is taken off get it back from the streams beside them, each model's its own.
    kept = [r for r in records if r["kind"] in ("redirect", "guarded")] + idle + broken
    with open(os.path.join(cfg.out, "records.jsonl"), "w") as f:
        f.writelines(json.dumps({**r, "correct": None, "asked": None, "delivered": None, "ended": "", "stated_wrong": None}) + "\n" for r in kept)
    assert rescore(cfg.out, tasks) == kept, kept
    # Without its stream a run is scored only when it broke off before it had asked for anything.
    os.remove(os.path.join(cfg.out, "raw", broken[-1]["name"] + ".jsonl"))
    for but in ({}, {"tided_calls": 1}, {"direct_calls": 1}, {"site_requests": 1}, {"error": ""}):
        with open(os.path.join(cfg.out, "records.jsonl"), "w") as f:
            f.write(json.dumps({**broken[-1], **but}) + "\n")
        try:
            assert rescore(cfg.out, tasks) == broken[-1:] and not but, but
        except SystemExit as e:
            assert but and broken[-1]["name"] in str(e), e
    print(summary(records)); print(); print(by_task(records))
    print("agents selftest: PASS (%d runs, browser %s)" % (len(records), "found" if browser else "not found"))


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--agent", choices=sorted(AGENTS), default="claude")
    ap.add_argument("--arms", default="alone,tided")
    ap.add_argument("--runs", type=int, default=3)
    ap.add_argument("--only", default="", help="comma-separated task ids")
    ap.add_argument("--tasks", default=os.path.join(HERE, "agents", "tasks.json"))
    ap.add_argument("--tided-bin", default="", help="path to the tided binary")
    ap.add_argument("--driver-cdp", default="", help="path to tided-driver-cdp, the browser driver that reports the HTTP status")
    ap.add_argument("--claude-bin", default=shutil.which("claude") or "claude")
    ap.add_argument("--codex-bin", default=shutil.which("codex") or "codex")
    ap.add_argument("--model", default="", help="model name for the agent; the agent's default when empty")
    ap.add_argument("--url", default="http://127.0.0.1:8080", help="OpenAI-compatible server, for --agent local")
    ap.add_argument("--max-steps", type=int, default=8)
    ap.add_argument("--max-tokens", type=int, default=4000)
    ap.add_argument("--max-usd", type=float, default=1.0, help="spending cap of one claude run")
    ap.add_argument("--timeout", type=int, default=420, help="seconds before one run is stopped")
    ap.add_argument("--jobs", type=int, default=1)
    ap.add_argument("--out", default="")
    ap.add_argument("--keep-work", action="store_true")
    ap.add_argument("--selftest", action="store_true")
    ap.add_argument("--rescore", default="", metavar="DIR", help="score the runs kept in DIR, an earlier --out, again; runs nothing")
    cfg = ap.parse_args()
    if cfg.rescore:
        records = rescore(cfg.rescore, json.load(open(cfg.tasks)))
        print("SUMMARY\n" + summary(records) + "\n\n" + by_task(records))
        return
    if not cfg.tided_bin:
        ap.error("--tided-bin is needed to run an agent")
    cfg.tided_bin = os.path.abspath(cfg.tided_bin)
    cfg.driver_cdp = os.path.abspath(cfg.driver_cdp) if cfg.driver_cdp else ""
    cfg.out = os.path.abspath(cfg.out) if cfg.out else tempfile.mkdtemp(prefix="tided-agents-")
    os.makedirs(os.path.join(cfg.out, "raw"), exist_ok=True)
    tasks = json.load(open(cfg.tasks))
    if cfg.selftest:
        return selftest(cfg, tasks)
    if cfg.only:
        tasks = [t for t in tasks if t["id"] in cfg.only.split(",")]
    jobs = [(arm, t, n) for n in range(1, cfg.runs + 1) for t in tasks for arm in cfg.arms.split(",")]
    for arm, t, n in jobs:
        name = run_name(cfg.agent, cfg.model, arm, t["id"], n)
        if os.path.exists(os.path.join(cfg.out, "raw", name + ".jsonl")):
            ap.error("--out holds the run %s already: name another directory" % name)
    cfg.live = {}
    for t in tasks:
        if t.get("truth"):
            cfg.live[t["id"]] = live_truth(t)
            print("truth %s = %s (read %s)" % (t["id"], cfg.live[t["id"]], datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%MZ")), file=sys.stderr)
    records = []
    with concurrent.futures.ThreadPoolExecutor(max_workers=cfg.jobs) as pool, open(os.path.join(cfg.out, "records.jsonl"), "a") as out:
        for rec in pool.map(lambda j: run_one(cfg, cfg.agent, *j), jobs):
            records.append(rec)
            out.write(json.dumps(rec) + "\n"); out.flush()
            print("%s %s %s run %d: %s (answer %r, truth %r, tided calls %d, direct calls %d, %.0fs)%s" % (
                rec["agent"], rec["arm"], rec["task"], rec["run"], rec["ended"], rec["answer"], rec["truth"],
                rec["tided_calls"], rec["direct_calls"], rec["seconds"], " error: " + rec["error"] if rec["error"] else ""), file=sys.stderr)
    print("SUMMARY\n" + summary(records) + "\n\n" + by_task(records))
    cost = [r["cost_usd"] for r in records if r["cost_usd"] is not None]
    if cost:
        print("\ncost reported by the agent: %.2f USD over %d runs" % (sum(cost), len(cost)))
    print("records: " + os.path.join(cfg.out, "records.jsonl"))


if __name__ == "__main__":
    main()
