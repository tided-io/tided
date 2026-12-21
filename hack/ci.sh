#!/bin/sh
# Single local proof-of-record commit gate for TIDED.
# Set TIDED_LAB=1 to execute manual lab gates.
# Set TIDED_CI_SKIP_LOOPBACK=1 only in restricted sandboxes that forbid 127.0.0.1 TCP sockets.
set -eu

ROOT="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
cd "$ROOT"

echo "==> [ci] 1. workflow hygiene (no hosted GitHub Actions workflows)"
if [ -d ".github/workflows" ]; then
  echo "FAIL: .github/workflows must not exist; local hack/ci.sh is the gate of record" >&2
  exit 1
fi

echo "==> [ci] 2. private-term scrub and TIDED brand gate (hack/check.sh)"
sh hack/check.sh

echo "==> [ci] 3. gofmt check"
UNFMT="$(gofmt -l cmd internal)"
if [ -n "$UNFMT" ]; then
  echo "FAIL: unformatted Go files:" >&2
  echo "$UNFMT" >&2
  exit 1
fi

echo "==> [ci] 4. go vet ./..."
go vet ./...

echo "==> [ci] 5. three-target CGO_ENABLED=0 build check (DR-002 / R-26)"
TMP_BUILD="$(mktemp -d)"
trap 'rm -rf "$TMP_BUILD"' EXIT
for pair in darwin:arm64 linux:amd64 windows:amd64; do
  os_name="${pair%:*}"
  arch_name="${pair#*:}"
  GOOS="$os_name" GOARCH="$arch_name" CGO_ENABLED=0 go build -o "$TMP_BUILD/tided-$os_name-$arch_name" ./cmd/tided
  echo "  built $os_name/$arch_name (CGO_ENABLED=0)"
done

echo "==> [ci] 6. go test -race"
if [ "${TIDED_CI_SKIP_LOOPBACK:-0}" = "1" ]; then
  echo "  note: TIDED_CI_SKIP_LOOPBACK=1 -> running non-loopback packages (internal/news needs loopback TCP)"
  go test -race ./cmd/tided ./internal/budget ./internal/corridor ./internal/discover ./internal/envelope ./internal/fetch ./internal/freshness ./internal/manifest ./internal/mcpserver ./internal/netguard ./internal/pagecomp ./internal/policy ./internal/reader ./internal/robots ./internal/store ./internal/upkeep
else
  go test -race ./...
fi

echo "==> [ci] 7. acceptance manifest dispatch (hack/acceptance/phases.json)"
python3 - "$ROOT" "${TIDED_LAB:-0}" "${TIDED_CI_SKIP_LOOPBACK:-0}" <<'PY'
import json, os, subprocess, sys

root = sys.argv[1]
run_lab = sys.argv[2] == "1"
skip_loopback = sys.argv[3] == "1"

with open(os.path.join(root, "hack", "acceptance", "phases.json"), "r", encoding="utf-8") as f:
    manifest = json.load(f)

gates = manifest.get("gates", {})
assert gates, "phases.json has no gates"

for gid, cfg in gates.items():
    script = cfg["script"]
    abs_script = os.path.join(root, script)
    assert os.path.isfile(abs_script), f"missing gate script: {script}"
    manual = bool(cfg.get("manual", False))
    skeleton = bool(cfg.get("skeleton", False))
    requires = cfg.get("requires", [])

    if manual and not run_lab:
        print(f"  [{gid}] manual lab gate ({script}) -> pending lab (set TIDED_LAB=1 to run)")
        continue

    if skeleton:
        with open(abs_script, "r", encoding="utf-8") as sf:
            body = sf.read()
        assert "TIDED-SKELETON" in body, f"skeleton gate {script} missing TIDED-SKELETON sentinel"
        res = subprocess.run(["sh", abs_script], cwd=root, capture_output=True, text=True)
        assert res.returncode != 0, f"FAIL: skeleton gate {gid} ({script}) exited 0; skeletons must stay red"
        print(f"  [{gid}] skeleton gate ({script}) -> honestly red (exit {res.returncode})")
        continue

    if skip_loopback and "loopback" in requires:
        print(f"  [{gid}] skipped under TIDED_CI_SKIP_LOOPBACK=1 ({script} requires loopback)")
        continue

    print(f"  [{gid}] running {script}...")
    res = subprocess.run(["sh", abs_script], cwd=root)
    if res.returncode != 0:
        sys.exit(res.returncode)
    print(f"  [{gid}] PASS ({script})")
PY

echo "==> [ci] 8. statutory-source fixture gate"
if [ "${TIDED_CI_SKIP_LOOPBACK:-0}" = "1" ]; then
  echo "  skipped under TIDED_CI_SKIP_LOOPBACK=1 (hack/acceptance/statutory_sources.sh requires loopback)"
else
  sh hack/acceptance/statutory_sources.sh
fi

echo "==> [ci] 9. DCO sign-off check on branch commits"
BASE_REF=""
if git rev-parse --verify origin/main >/dev/null 2>&1; then
  BASE_REF="origin/main..HEAD"
elif git rev-parse --verify main >/dev/null 2>&1; then
  BASE_REF="main..HEAD"
fi
if [ -n "$BASE_REF" ]; then
  BAD=""
  for sha in $(git rev-list "$BASE_REF"); do
    if ! git show -s --format=%B "$sha" | grep -q '^Signed-off-by: '; then
      BAD="$BAD $sha"
    fi
  done
  if [ -n "$BAD" ]; then
    echo "FAIL: branch commits missing Signed-off-by trailer:$BAD" >&2
    exit 1
  fi
  echo "  all branch commits carry Signed-off-by trailer"
else
  echo "  no base ref found; skipping branch DCO range check"
fi

echo "==> [ci] GREEN"
