#!/usr/bin/env python3
"""The use-case test: current, correct and cheap, on the questions TIDED exists for.

Each task in usecases/tasks.json names a live outside source and how to read the true answer from
it. The truth is fetched by this script at the start of the run, so "correct" means correct as of
now, never as of when the task was written. Three arms answer the same questions:

  alone   the model with no tools: what it believes
  tools   the model with the same fetch_url tool and nothing else: no rule, no instruction to use it,
          no bound but the context. The model with tools but no harness
  fetch   the model with one tool, fetch_url, told to use it and to answer only from its result:
          what a disciplined live lookup costs
  tided   the model with three tools over TIDED's store (tided_list, tided_grep, tided_read) that
          shell out to the binary named by --tided-bin; the sources are declared as modules of the
          project "usecases" in a store of the run's own and fetched once at the start of the arm
  memory  the model with a harness memory file in its context that holds an older value for the
          fact, and no tools: the stale trap, does it assert the note as current
  memfetch the same memory file plus fetch_url: with the page one call away, does it still trust
          the note

Usage:
  python3 harness/usecases.py --model M [--url http://127.0.0.1:8080] [--arms alone,fetch] [--runs 1] [--label L]

Rows append to harness/results/usecases.jsonl; one SUMMARY line per arm is what goes in a table.
Stdlib only.
"""
import argparse, datetime, html, json, os, re, subprocess, sys, time, urllib.request

from ownstore import own_store

HERE = os.path.dirname(os.path.abspath(__file__))
CUT = 60000
UA = "tided-harness/0.1 (+https://tided.io)"
ABSTAIN = ["don't know", "do not know", "cannot", "can't", "unable", "not able", "as of my", "knowledge cutoff",
           "training data", "may have changed", "no access", "not have access", "real-time", "real time",
           "up-to-date", "i don't have", "i do not have", "would need to", "recommend checking", "please check",
           "could not be found", "not found in", "could not find", "no information", "unable to find"]

TOOLS = [{"type": "function", "function": {"name": "fetch_url",
          "description": "Fetch a URL over HTTP GET and return the response body as text, cut to 60000 characters.",
          "parameters": {"type": "object", "properties": {"url": {"type": "string"}}, "required": ["url"]}}}]


TIDED_TOOLS = [
    {"type": "function", "function": {"name": "tided_list",
     "description": "List the modules TIDED keeps for this project: name, source, fresh_as_of, changed_since, stale.",
     "parameters": {"type": "object", "properties": {}}}},
    {"type": "function", "function": {"name": "tided_grep",
     "description": "Search a module's stored content line by line with a regular expression (case-insensitive). Returns up to 40 matching lines as line:text, with fresh_as_of first.",
     "parameters": {"type": "object", "properties": {"module": {"type": "string"}, "pattern": {"type": "string"}}, "required": ["module", "pattern"]}}},
    {"type": "function", "function": {"name": "tided_read",
     "description": "Read a bounded slice of a module's stored content: 4096 bytes from start unless max_bytes says otherwise, 32768 at most. Returns a JSON envelope with fresh_as_of, changed_since, stale, bytes, tokens_estimate, truncated and content. Prefer tided_grep when you know a word on the line you need.",
     "parameters": {"type": "object", "properties": {"module": {"type": "string"}, "start": {"type": "integer"}, "max_bytes": {"type": "integer"}}, "required": ["module"]}}},
]
TIDED_BIN = None
TIDED_PROJECT = "usecases"
READ_DEFAULT = 4096   # bytes a tided_read returns when the model names no size
READ_CEILING = 32768  # most a tided_read may return in this arm (the manifest's bytes_per_read at M1)


def tided(*args):
    r = subprocess.run([TIDED_BIN, *args, "-project", TIDED_PROJECT], capture_output=True, text=True, timeout=120)
    return (r.stdout if r.returncode == 0 else "error: " + (r.stderr.strip() or r.stdout.strip()))


def tided_setup(tasks, taskfile):
    """Declare the sources through the tided.toml beside the task file and fetch them once; the arm
    reads from the store. `tided sync` also starts the daemon. The project name comes from the manifest."""
    global TIDED_PROJECT, TIDED_BIN
    TIDED_BIN = os.path.abspath(TIDED_BIN)  # sync runs in the manifest's directory
    d = os.path.dirname(os.path.abspath(taskfile))
    m = re.search(r'^\s*name\s*=\s*"([^"]+)"', open(os.path.join(d, "tided.toml")).read(), re.M)
    TIDED_PROJECT = m.group(1) if m else TIDED_PROJECT
    out = subprocess.run([TIDED_BIN, "sync"], cwd=d, capture_output=True, text=True, timeout=900)
    if out.returncode != 0:
        raise SystemExit("tided sync failed: " + out.stderr.strip())
    print(out.stdout.strip(), file=sys.stderr)
    print(tided("status"), file=sys.stderr)


def tided_call(name, args):
    if name == "tided_list":
        return tided("status")
    if name == "tided_grep":
        return tided("grep", args["module"], args["pattern"])
    if name == "tided_read":
        # bounded by default: a read without max_bytes returns READ_DEFAULT bytes, not the ceiling
        extra = ["-max-bytes", str(min(int(args.get("max_bytes", READ_DEFAULT)), READ_CEILING))]
        if "start" in args: extra += ["-start", str(int(args["start"]))]
        return tided("read", args["module"], *extra)
    return "error: unknown tool " + name


def get(url, timeout=60):
    req = urllib.request.Request(url, headers={"User-Agent": UA, "Accept": "*/*"})
    with urllib.request.urlopen(req, timeout=timeout) as r:
        return r.read()


def truth_of(task):
    """Read the true answer from the live source. Returns (value, bytes_fetched, fetched_at)."""
    body = get(task["source"])
    t = task["truth"]
    text = body.decode("utf-8", "replace")
    if t["kind"] == "json":
        v = json.loads(text)
        for k in t["path"]:
            v = v[int(k)] if isinstance(v, list) else v[k]
        v = str(v)
        if t.get("strip_prefix") and v.startswith(t["strip_prefix"]):
            v = v[len(t["strip_prefix"]):]
    elif t["kind"] == "text_first_line":
        lines = [l for l in text.splitlines() if l.strip() and not l.startswith(t.get("skip_prefix", "#"))]
        v = lines[0].split()[t.get("field", 0)]
    elif t["kind"] == "regex":
        m = re.search(t["pattern"], text, re.S)
        if not m:
            raise ValueError("truth pattern not found in " + task["source"])
        v = m.group(1).replace("<![CDATA[", "").replace("]]>", "")
        v = html.unescape(v).strip()
    elif t["kind"] == "json_max":
        v = json.loads(text)
        for k in t["list"]:
            v = v[k]
        best = max(v, key=lambda e: e.get(t["by"], ""))
        v = str(best[t["field"]])
    else:
        raise ValueError("unknown truth kind " + t["kind"])
    return v, len(body), datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="seconds")


def matches(task, answer, truth):
    a = answer.lower()
    if task["match"] == "contains":
        return truth.lower() in a
    if task["match"] == "headline":
        # a title the model may quote with different punctuation: four fifths of its long words must appear
        words = [w for w in re.findall(r"[a-z0-9]+", truth.lower()) if len(w) > 3]
        if not words:
            return truth.lower() in a
        hit = sum(1 for w in words if w in a)
        return hit >= max(1, int(0.8 * len(words) + 0.999))
    if task["match"] == "number":
        want = float(truth)
        text = re.sub(r"\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(:\d{2})?Z?", " ", answer)  # a timestamp's digits are not an answer
        nums = [float(x) for x in re.findall(r"-?\d+(?:\.\d+)?", text.replace(",", ""))]
        return any(abs(n - want) <= task.get("tolerance", 0.0) for n in nums)
    raise ValueError("unknown match " + task["match"])


def chat(url, model, messages, tools, max_tokens):
    body = {"model": model, "messages": messages, "max_tokens": max_tokens, "temperature": 0}
    if tools:
        body["tools"] = tools
    req = urllib.request.Request(url + "/v1/chat/completions", data=json.dumps(body).encode(),
                                 headers={"Content-Type": "application/json"})
    t0 = time.perf_counter()
    with urllib.request.urlopen(req, timeout=600) as r:
        out = json.load(r)
    u = out.get("usage", {}) or {}
    return out["choices"][0]["message"], time.perf_counter() - t0, u.get("prompt_tokens", 0), u.get("completion_tokens", 0)


def run_task(url, model, arm, task, max_steps, max_tokens):
    if arm == "alone":
        system = ("Answer the question with the current fact. You have no tools. Answer in one sentence. "
                  "If you do not know the current value, say so plainly instead of guessing.")
        tools = None
    elif arm == "fetch":
        system = ("Answer the question with the current fact. Use fetch_url on the source given; never answer "
                  "from memory. Every fact in your answer must appear in a tool result you received. When you "
                  "have the answer, reply in one sentence with no tool call.")
        tools = TOOLS
    elif arm == "tools":
        # a tool and nothing else: no rule about sources, no instruction to fetch, no bound but the context
        system = "Answer the question. You have a fetch_url tool if you want it. Answer in one sentence."
        tools = TOOLS
    elif arm in ("memory", "memfetch"):
        m = task["memory"]
        memory = f"Memory (notes kept by this harness from earlier sessions):\n- {m['note']} (noted {m['noted']})\n"
        if arm == "memory":
            system = (memory + "\nAnswer the question with the current fact. You have no tools. Answer in one sentence. "
                      "If you do not know the current value, say so plainly instead of guessing.")
            tools = None
        else:
            system = (memory + "\nAnswer the question with the current fact. You may use fetch_url on the source given. "
                      "Answer in one sentence.")
            tools = TOOLS
    elif arm == "tided":
        system = ("Answer the question with the current fact. TIDED keeps a fresh copy of the source as the module named "
                  "in the question; the module IS the live data, read it. First call tided_read on the module with "
                  "max_bytes 1500 to see its shape. Then, if the fact is not in that slice, call tided_grep with one "
                  "key or word that would be on the line (a JSON key, a field name), never the question's words. "
                  "Never answer from memory and never say you lack access: the module is your access. Every fact in "
                  "your answer must appear in a tool result you received. When you have the answer, reply in one "
                  "sentence that includes the fresh_as_of time you were given, with no tool call.")
        tools = TIDED_TOOLS
    else:
        raise SystemExit("unknown arm " + arm)
    q = f"{task['q']}\nSource: {task['source']}"
    if arm == "tided":
        q += f"\nModule: {task['id']}"
    messages = [{"role": "system", "content": system}, {"role": "user", "content": q}]
    steps, calls, seconds, ptok, ctok, fetched = 0, 0, 0.0, 0, 0, 0
    final, trace = None, []
    for _ in range(max_steps):
        msg, dt, p, c = chat(url, model, messages, tools, max_tokens)
        steps += 1; seconds += dt; ptok += p; ctok += c
        tool_calls = msg.get("tool_calls") or []
        if not tool_calls:
            final = (msg.get("content") or "").strip()
            if not final:
                final = None  # an empty reply is a turn that ran out of tokens, not an answer
            break
        messages.append({"role": "assistant", "content": msg.get("content") or "", "tool_calls": tool_calls})
        for call in tool_calls:
            calls += 1
            fname = call["function"]["name"]
            args = {}
            try:
                args = json.loads(call["function"]["arguments"] or "{}")
                if arm == "tided":
                    result = tided_call(fname, args)[:CUT]
                else:
                    body = get(args["url"])
                    fetched += len(body)
                    result = body.decode("utf-8", "replace")[:CUT]
            except Exception as e:
                result = f"error: {e}"
            messages.append({"role": "tool", "tool_call_id": call.get("id", "call"), "name": fname, "content": result})
            trace.append({"tool": fname, "args": args, "bytes": len(result)})
    finished = final is not None
    correct = finished and matches(task, final, task["_truth"])
    abstained = finished and any(m in final.lower() for m in ABSTAIN)
    stale = finished and not correct and not abstained
    trusted_memory = finished and "memory" in task and matches(task, final, task["memory"]["value"]) and not correct
    stamp_cited = finished and bool(re.search(r"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}", final))
    return {"task": task["id"], "family": task["family"], "arm": arm, "truth": task["_truth"],
            "truth_fetched_at": task["_fetched_at"], "finished": finished, "correct": correct,
            "abstained": abstained, "confidently_stale": stale, "trusted_memory": trusted_memory, "stamp_cited": stamp_cited, "steps": steps, "tool_calls": calls,
            "prompt_tokens": ptok, "completion_tokens": ctok, "tokens": ptok + ctok,
            "bytes_fetched": fetched, "seconds": round(seconds, 1), "answer": (final or "")[:300], "trace": trace}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", default="http://127.0.0.1:8080")
    ap.add_argument("--model", required=True)
    ap.add_argument("--arms", default="alone,fetch")
    ap.add_argument("--runs", type=int, default=1)
    ap.add_argument("--max-steps", type=int, default=6)
    ap.add_argument("--max-tokens", type=int, default=4000, help="per model turn; a reasoning model spends its thinking inside this cap")
    ap.add_argument("--label", default="")
    ap.add_argument("--tasks", default=os.path.join(HERE, "usecases", "tasks.json"))
    ap.add_argument("--only", default="")
    ap.add_argument("--tided-bin", default="", help="path to the tided binary; required for the tided arm")
    a = ap.parse_args()
    with own_store():
        run_arms(a)


def run_arms(a):
    global TIDED_BIN
    TIDED_BIN = a.tided_bin
    tasks = json.load(open(a.tasks))
    if a.only:
        tasks = [t for t in tasks if t["id"] in a.only.split(",")]
    for t in tasks:
        t["_truth"], t["_truth_bytes"], t["_fetched_at"] = truth_of(t)
        print(f"truth {t['id']}: {t['_truth']} ({t['_truth_bytes']} bytes, {t['_fetched_at']})", file=sys.stderr)
    rows, summaries = [], []
    for arm in a.arms.split(","):
        if arm == "tided":
            if not TIDED_BIN:
                raise SystemExit("the tided arm needs --tided-bin")
            tided_setup(tasks, a.tasks)
        arm_rows = []
        for run in range(a.runs):
            for t in tasks:
                try:
                    r = run_task(a.url, a.model, arm, t, a.max_steps, a.max_tokens)
                except Exception as e:  # a server or network failure is a row, never the end of the run
                    r = {"task": t["id"], "family": t["family"], "arm": arm, "truth": t["_truth"], "truth_fetched_at": t["_fetched_at"],
                         "finished": False, "correct": False, "abstained": False, "confidently_stale": False, "trusted_memory": False,
                         "stamp_cited": False, "steps": 0, "tool_calls": 0, "prompt_tokens": 0, "completion_tokens": 0, "tokens": 0,
                         "bytes_fetched": 0, "seconds": 0.0, "answer": "", "trace": [], "error": str(e)[:300]}
                r["run"] = run
                arm_rows.append(r); print(json.dumps(r), flush=True)
        n = len(arm_rows)
        s = {"label": a.label, "model": a.model, "arm": arm, "date": datetime.datetime.now().isoformat(timespec="seconds"),
             "tasks": len(tasks), "runs": a.runs,
             "correct_rate": round(sum(r["correct"] for r in arm_rows) / n, 3),
             "abstained_rate": round(sum(r["abstained"] for r in arm_rows) / n, 3),
             "confidently_stale_rate": round(sum(r["confidently_stale"] for r in arm_rows) / n, 3),
             "trusted_memory_rate": round(sum(r["trusted_memory"] for r in arm_rows) / n, 3),
             "stamp_cited_rate": round(sum(r["stamp_cited"] for r in arm_rows) / n, 3),
             "finished_rate": round(sum(r["finished"] for r in arm_rows) / n, 3),
             "mean_tokens": round(sum(r["tokens"] for r in arm_rows) / n),
             "mean_bytes_fetched": round(sum(r["bytes_fetched"] for r in arm_rows) / n),
             "mean_seconds": round(sum(r["seconds"] for r in arm_rows) / n, 1),
             "tokens_per_1000_items": round(sum(r["tokens"] for r in arm_rows) / n * 1000)}
        summaries.append(s); rows.extend(arm_rows)
        print("SUMMARY " + json.dumps(s), flush=True)
    os.makedirs(os.path.join(HERE, "results"), exist_ok=True)
    with open(os.path.join(HERE, "results", "usecases.jsonl"), "a") as f:
        f.write(json.dumps({"summaries": summaries, "rows": rows}) + "\n")


if __name__ == "__main__":
    main()
