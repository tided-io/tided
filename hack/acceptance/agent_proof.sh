#!/bin/sh
# Offline loopback acceptance proof for the agent proof harness (R-68, docs/design/agent-proof.md).
# It runs `harness/agents.py --selftest`: a scripted stand-in takes the model's place, and the six
# loopback tasks run in both arms through the real site, the real `tided mcp -fetch` server and
# the real grading. No model, no agent and no outside network are used.
set -eu
cd "$(dirname "$0")/../.."

if [ "${TIDED_CI_SKIP_LOOPBACK:-0}" = "1" ]; then
  echo "agent_proof: skipped under TIDED_CI_SKIP_LOOPBACK=1 (requires loopback HTTP)"
  exit 0
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
go build -o "$work/tided" ./cmd/tided
python3 harness/agents.py --selftest --tided-bin "$work/tided" --out "$work/out" > "$work/selftest.log" 2>&1 || {
  echo "agent_proof: the self-test failed"; cat "$work/selftest.log"; exit 1; }
tail -1 "$work/selftest.log"
grep -q "^agents selftest: PASS" "$work/selftest.log" || { echo "agent_proof: no PASS line"; exit 1; }
echo "agent_proof: PASS"
