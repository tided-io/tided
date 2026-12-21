#!/bin/sh
# M3 manual lab gate (runs only when TIDED_LAB=1 on a clean macOS VM with signed/notarized binary).
# Verifies install.sh plan, Gatekeeper spctl assessment, quarantine xattr inspection,
# per-user launchd registration dry-run, and working `tided status`.
set -eu

ROOT="$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)"
cd "$ROOT"

BIN="${TIDED_M3_BIN:-}"
if [ -z "$BIN" ]; then
  BIN="$(command -v tided || true)"
fi
if [ -z "$BIN" ] || [ ! -x "$BIN" ]; then
  echo "M3: fail — no installed tided binary found (set TIDED_M3_BIN or install via brew / install.sh)" >&2
  exit 1
fi

echo "==> [m3] 1. verify install.sh --dry-run plan"
sh "$ROOT/install.sh" --dry-run --version v0.1.0 >/dev/null

echo "==> [m3] 2. verify codesign and Gatekeeper assessment on $BIN"
if [ "$(uname -s)" != "Darwin" ]; then
  echo "M3: fail — fresh-VM Gatekeeper check requires macOS Darwin" >&2
  exit 1
fi
codesign --verify --strict --verbose=2 "$BIN"
spctl --assess --type execute --verbose=4 "$BIN"

echo "==> [m3] 3. record com.apple.quarantine xattr status"
if xattr -p com.apple.quarantine "$BIN" >/dev/null 2>&1; then
  echo "  quarantine xattr: present (Gatekeeper online ticket assessment passed above)"
else
  echo "  quarantine xattr: absent"
fi

echo "==> [m3] 4. verify per-user launchd install/uninstall dry-run and working status"
TMP_HOME="$(mktemp -d)"
trap 'rm -rf "$TMP_HOME"' EXIT
TIDED_HOME="$TMP_HOME" "$BIN" install -dry-run >/dev/null
TIDED_HOME="$TMP_HOME" "$BIN" uninstall -dry-run >/dev/null
TIDED_HOME="$TMP_HOME" "$BIN" status -json >/dev/null

echo "M3: met"
