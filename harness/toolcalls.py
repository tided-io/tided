#!/usr/bin/env python3
"""Tool-call reliability of a local model behind an OpenAI-compatible server.

The reference harness, read-only form: a minimal agent loop with three
read-only tools over one source tree, and tasks whose answers are known
(tasks/tree.json asks about this repository). Per task and run it records: every assistant
turn that was a tool call and whether it was well-formed (parsed, named a
known tool, arguments matched the schema), whether the model finished with a
final answer, how many steps it took, and whether the answer contains the
expected string. The summary gives the two rates that matter for a harness:
well-formed tool calls over all tool calls, and tasks solved over all tasks.
"""
import argparse, datetime, json, os, re, subprocess, sys, time, urllib.request

from ownstore import own_store

HERE = os.path.dirname(os.path.abspath(__file__))
RULE = ""

TOOLS = [
    {"type": "function", "function": {"name": "list_dir", "description": "List the entries of a directory in the source tree.",
        "parameters": {"type": "object", "properties": {"path": {"type": "string", "description": "Directory path relative to the tree root; '.' for the root."}}, "required": ["path"]}}},
    {"type": "function", "function": {"name": "read_file", "description": "Read a text file from the source tree. Returns at most 400 lines.",
        "parameters": {"type": "object", "properties": {"path": {"type": "string"}, "start_line": {"type": "integer", "description": "First line to return, 1-based. Default 1."}}, "required": ["path"]}}},
    {"type": "function", "function": {"name": "grep", "description": "Search the source tree for a regular expression. Returns up to 40 matching lines as path:line:text.",
        "parameters": {"type": "object", "properties": {"pattern": {"type": "string"}, "path": {"type": "string", "description": "Subdirectory to search; '.' for the whole tree."}}, "required": ["pattern"]}}},
]
SCHEMA = {t["function"]["name"]: t["function"]["parameters"] for t in TOOLS}

class TidedMCP:
    """A minimal MCP client over stdio to `tided mcp`, run in the tree root (whose tided.toml
    declares the tree as a folder module). The harness's three tools map onto TIDED's: list_dir
    onto the resource list, read_file onto a bounded tided_read of one path, grep onto tided_grep.
    Every result comes back with fresh_as_of attached, which is the point of the exercise."""

    def __init__(self, binary, root, module="repo", harness="toolcalls"):
        self.module = module
        self.p = subprocess.Popen([binary, "mcp"], cwd=root, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
        self.n = 0
        self.call("initialize", {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": harness, "version": "0"}})
        self.notify("notifications/initialized")
        self.paths = sorted(r["uri"].split("/", 4)[-1] for r in self.call("resources/list", {})["resources"])

    def notify(self, method, params=None):
        self.p.stdin.write(json.dumps({"jsonrpc": "2.0", "method": method, "params": params or {}}) + "\n"); self.p.stdin.flush()

    def call(self, method, params):
        self.n += 1
        self.p.stdin.write(json.dumps({"jsonrpc": "2.0", "id": self.n, "method": method, "params": params}) + "\n"); self.p.stdin.flush()
        while True:
            line = self.p.stdout.readline()
            if not line:
                raise RuntimeError("tided mcp closed")
            msg = json.loads(line)
            if msg.get("id") == self.n:
                if "error" in msg:
                    raise RuntimeError(msg["error"].get("message", "mcp error"))
                return msg["result"]

    def tool(self, name, args):
        r = self.call("tools/call", {"name": name, "arguments": args})
        return r["content"][0]["text"]

    def run_tool(self, name, args):
        if name == "list_dir":
            d = (args.get("path") or ".").strip("/")
            d = "" if d in ("", ".") else d + "/"
            seen = []
            for p in self.paths:
                if p.startswith(d):
                    head = p[len(d):].split("/", 1)[0]
                    if head not in seen:
                        seen.append(head)
            return "\n".join(seen[:200]) or "(no entries)"
        if name == "read_file":
            path = args["path"].lstrip("./")
            start = int(args.get("start_line", 1) or 1)
            raw = self.tool("tided_read", {"module": self.module, "path": path, "max_bytes": 65536})
            if raw.startswith("error:"):
                return raw.replace("has no path", "has no file", 1)  # the same shape as a direct read's error
            env = json.loads(raw)
            if env.get("refused"):
                return f"error: refused by {env['refused']}"
            lines = env["content"].splitlines()
            body = "\n".join(f"{i+1}: {l}" for i, l in enumerate(lines[start-1:start-1+400], start=start-1))
            return f"fresh_as_of={env['fresh_as_of']} stale={env['stale']}\n" + body
        if name == "grep":
            path = (args.get("path") or ".").strip()
            params = {"module": self.module, "pattern": args["pattern"]}
            if path not in ("", "."):
                params["path"] = path.lstrip("./")
            out = self.tool("tided_grep", params)
            lines = out.splitlines()
            # the freshness line stays on hits; a miss reads exactly as a direct miss does
            if len(lines) >= 2 and lines[1] == "(no matches)":
                return "(no matches)"
            return out
        raise ValueError(f"unknown tool {name}")

    def close(self):
        try:
            self.p.stdin.close(); self.p.wait(timeout=5)
        except Exception:
            pass


VIA = None  # a TidedMCP when --via-tided is given


def run_tool(root, name, args):
    if VIA is not None:
        return VIA.run_tool(name, args)
    def safe(p):
        p = os.path.normpath(os.path.join(root, p or "."))
        if not p.startswith(root): raise ValueError("path escapes the tree")
        return p
    if name == "list_dir":
        p = safe(args.get("path", "."))
        return "\n".join(sorted(os.listdir(p))[:200])
    if name == "read_file":
        p = safe(args["path"]); start = int(args.get("start_line", 1) or 1)
        lines = open(p, errors="replace").read().splitlines()
        return "\n".join(f"{i+1}: {l}" for i, l in enumerate(lines[start-1:start-1+400], start=start-1))
    if name == "grep":
        p = safe(args.get("path", "."))
        out = subprocess.run(["grep", "-rnE", "--include=*.go", "--include=*.md", "--include=*.sh", "--include=*.yaml", "--include=*.json", "--include=*.toml", "--include=*.py", args["pattern"], p],
                             capture_output=True, text=True).stdout.splitlines()[:40]
        return "\n".join(l.replace(root + "/", "") for l in out) or "(no matches)"
    raise ValueError(f"unknown tool {name}")

def well_formed(call):
    try:
        name = call["function"]["name"]; args = json.loads(call["function"]["arguments"] or "{}")
    except Exception:
        return False, "arguments not JSON"
    if name not in SCHEMA: return False, f"unknown tool {name}"
    sch = SCHEMA[name]
    for req in sch.get("required", []):
        if req not in args: return False, f"missing {req}"
    for k, v in args.items():
        if k not in sch["properties"]: return False, f"unexpected argument {k}"
        want = sch["properties"][k]["type"]
        if want == "string" and not isinstance(v, str): return False, f"{k} not a string"
        if want == "integer" and not isinstance(v, int): return False, f"{k} not an integer"
    return True, ""

def chat(url, model, messages, max_tokens):
    body = json.dumps({"model": model, "messages": messages, "tools": TOOLS, "max_tokens": max_tokens, "temperature": 0}).encode()
    req = urllib.request.Request(url + "/v1/chat/completions", data=body, headers={"Content-Type": "application/json"})
    t0 = time.perf_counter()
    with urllib.request.urlopen(req, timeout=600) as r:
        out = json.load(r)
    return out["choices"][0]["message"], time.perf_counter() - t0, out.get("usage", {})

def run_task(url, model, root, task, max_steps, max_tokens):
    system = ("You answer questions about a source tree using the tools. Call a tool whenever you need to look at the tree; "
              "never guess file contents. When you have the answer, reply with the answer in one or two sentences and no tool call." + (" " + RULE if RULE else ""))
    messages = [{"role": "system", "content": system}, {"role": "user", "content": task["q"]}]
    calls, errors, steps, elapsed = 0, [], 0, 0.0
    final = None
    trace = []
    for _ in range(max_steps):
        msg, dt, usage = chat(url, model, messages, max_tokens); steps += 1; elapsed += dt
        tool_calls = msg.get("tool_calls") or []
        if not tool_calls:
            final = (msg.get("content") or "").strip()
            raw = final
            # a tool call written as text instead of structured: count it as malformed
            if "<tool_call>" in raw or re.search(r'"name"\s*:\s*"(list_dir|read_file|grep)"', raw):
                calls += 1; errors.append("tool call emitted as text, not parsed")
                final = None
            break
        messages.append({"role": "assistant", "content": msg.get("content") or "", "tool_calls": tool_calls})
        for c in tool_calls:
            calls += 1
            ok, why = well_formed(c)
            if not ok:
                errors.append(why)
                result = f"error: {why}"
            else:
                try:
                    result = run_tool(root, c["function"]["name"], json.loads(c["function"]["arguments"] or "{}"))
                except Exception as e:
                    result = f"error: {e}"
            messages.append({"role": "tool", "tool_call_id": c.get("id", "call"), "name": c["function"]["name"], "content": result[:60000]})  # ~15K tokens at most; the window is 40K
            trace.append({"call": c["function"]["name"], "args": c["function"]["arguments"], "result_head": result[:160], "result_lines": result.count("\n") + 1})
    solved = bool(final) and any(exp.lower() in final.lower() for exp in task["expect"])
    return {"task": task["id"], "steps": steps, "tool_calls": calls, "malformed": len(errors), "errors": errors,
            "finished": final is not None, "solved": solved, "answer": (final or "")[:300], "seconds": round(elapsed, 1), "trace": trace}

def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", default="http://127.0.0.1:8080")
    ap.add_argument("--model", required=True)
    ap.add_argument("--root", required=True)
    ap.add_argument("--runs", type=int, default=3)
    ap.add_argument("--max-steps", type=int, default=8)
    ap.add_argument("--max-tokens", type=int, default=1500)
    ap.add_argument("--label", default="")
    ap.add_argument("--tasks", default=os.path.join(HERE, "tasks", "tree.json"), help="task file: a JSON list of {id, q, expect[]}")
    ap.add_argument("--only", default="", help="comma-separated task ids")
    ap.add_argument("--rule", default="", help="extra sentence appended to the system prompt")
    ap.add_argument("--ask", default="", help="one question of your own instead of the task file; prints the trace")
    ap.add_argument("--via-tided", default="", help="path to the tided binary: serve the tree through `tided mcp` (the tree's tided.toml declares it as the folder module 'repo') instead of reading it directly, from a store the run makes for itself and removes at its end")
    a = ap.parse_args()
    if a.via_tided:
        with own_store():
            run(a)
    else:
        run(a)


def run(a):
    global RULE, VIA
    RULE = a.rule
    if a.via_tided:
        root = os.path.abspath(a.root)
        subprocess.run([a.via_tided, "sync"], cwd=root, capture_output=True, text=True, timeout=300)
        VIA = TidedMCP(a.via_tided, root)
        print(f"via tided mcp: {len(VIA.paths)} paths in module repo", file=sys.stderr)
    if a.ask:
        root = os.path.abspath(a.root)
        r = run_task(a.url, a.model, root, {"id": "ask", "q": a.ask, "expect": []}, a.max_steps, a.max_tokens)
        for i, s in enumerate(r["trace"], 1):
            print(f"step {i}: {s['call']}({s['args']}) -> {s['result_lines']} lines")
            print("   " + s["result_head"].replace("\n", " | ")[:150])
        print(f"\nanswer ({r['steps']} model turns, {r['seconds']} s):\n{r['answer']}")
        return
    tasks = json.load(open(a.tasks))
    if a.only:
        tasks = [t for t in tasks if t["id"] in a.only.split(",")]
    root = os.path.abspath(a.root)
    rows = []
    for run in range(a.runs):
        for t in tasks:
            r = run_task(a.url, a.model, root, t, a.max_steps, a.max_tokens); r["run"] = run; rows.append(r)
            print(json.dumps(r), flush=True)
    calls = sum(r["tool_calls"] for r in rows); bad = sum(r["malformed"] for r in rows)
    summary = {"label": a.label, "model": a.model, "date": datetime.datetime.now().isoformat(timespec="seconds"),
               "tasks": len(tasks), "runs": a.runs, "tool_calls": calls, "malformed": bad,
               "well_formed_rate": round(1 - bad / calls, 3) if calls else None,
               "finished_rate": round(sum(r["finished"] for r in rows) / len(rows), 3),
               "solved_rate": round(sum(r["solved"] for r in rows) / len(rows), 3),
               "mean_steps": round(sum(r["steps"] for r in rows) / len(rows), 2),
               "mean_seconds": round(sum(r["seconds"] for r in rows) / len(rows), 1)}
    os.makedirs(os.path.join(HERE, "results"), exist_ok=True)
    with open(os.path.join(HERE, "results", "toolcalls.jsonl"), "a") as f:
        f.write(json.dumps({"summary": summary, "rows": rows}) + "\n")
    print("SUMMARY " + json.dumps(summary), flush=True)

if __name__ == "__main__":
    main()
