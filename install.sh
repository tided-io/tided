#!/bin/sh
# TIDED verified release installer (docs/DESIGN.md §5.4, M3.1-d3).
# Resolves the newest release (or --version vX.Y.Z), displays the exact plan before acting,
# downloads the binary archive + SHA256SUMS, verifies the SHA-256 digest fail-closed, and installs.
set -eu

REPO="tided-io/tided"
VERSION="${TIDED_VERSION:-}"
INSTALL_DIR="${TIDED_INSTALL_DIR:-$HOME/.local/bin}"
DRY_RUN=0
ASSUME_YES=0

usage() {
  cat <<'EOF'
Usage: sh install.sh [--version vX.Y.Z] [--dir PATH] [--dry-run] [--yes]

Options:
  --version vX.Y.Z  Install an explicit release tag (default: latest GitHub release)
  --dir PATH        Destination directory for the tided binary (default: ~/.local/bin)
  --dry-run         Print the exact download, checksum, and install plan without acting
  --yes             Proceed without interactive confirmation
EOF
}

while [ $# -gt 0 ]; do
  opt="${1}"
  case "$opt" in
    --version) VERSION="${2:?missing version}"; shift 2 ;;
    --dir) INSTALL_DIR="${2:?missing dir}"; shift 2 ;;
    --dry-run) DRY_RUN=1; shift ;;
    --yes|-y) ASSUME_YES=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "install.sh: unknown option: $opt" >&2; usage >&2; exit 2 ;;
  esac
done

OS_RAW="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH_RAW="$(uname -m)"
case "$OS_RAW" in
  darwin) OS="darwin" ;;
  linux)  OS="linux" ;;
  *) echo "install.sh: unsupported OS: $OS_RAW" >&2; exit 1 ;;
esac
case "$ARCH_RAW" in
  arm64|aarch64) ARCH="arm64" ;;
  x86_64|amd64)  ARCH="amd64" ;;
  *) echo "install.sh: unsupported architecture: $ARCH_RAW" >&2; exit 1 ;;
esac

if [ -z "$VERSION" ]; then
  if [ "$DRY_RUN" -eq 1 ]; then
    VERSION="latest"
  else
    VERSION="$(curl -fsSL "https://api.github.com/repos/$REPO/releases/latest" \
      | sed -n 's/.*"tag_name":[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
    if [ -z "$VERSION" ]; then
      echo "install.sh: could not resolve latest release tag for $REPO (pass --version vX.Y.Z)" >&2
      exit 1
    fi
  fi
fi

ARCHIVE="tided_${VERSION#v}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/$REPO/releases/download/$VERSION"
ARCHIVE_URL="$BASE_URL/$ARCHIVE"
SUMS_URL="$BASE_URL/SHA256SUMS"

cat <<EOF
TIDED install plan:
  version:     tided $VERSION ($OS/$ARCH)
  archive:     $ARCHIVE_URL
  checksums:   $SUMS_URL
  destination: $INSTALL_DIR/tided
EOF

if [ "$DRY_RUN" -eq 1 ]; then
  echo "dry-run: no files downloaded or modified."
  exit 0
fi

if [ "$ASSUME_YES" -ne 1 ] && [ -t 0 ]; then
  printf "Proceed with verified install? [y/N] "
  read -r reply
  case "$reply" in
    y|Y|yes|YES) ;;
    *) echo "cancelled."; exit 0 ;;
  esac
fi

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

curl -fsSL "$ARCHIVE_URL" -o "$TMP/$ARCHIVE"
curl -fsSL "$SUMS_URL" -o "$TMP/SHA256SUMS"

WANT_SHA=""
while read -r sha fname; do
  fname="${fname#\*}"
  if [ "$fname" = "$ARCHIVE" ]; then
    WANT_SHA="$sha"
    break
  fi
done < "$TMP/SHA256SUMS"
if [ -z "$WANT_SHA" ]; then
  echo "install.sh: $ARCHIVE not found in SHA256SUMS (fail-closed)" >&2
  exit 1
fi

if command -v shasum >/dev/null 2>&1; then
  GOT_SHA="$(shasum -a 256 "$TMP/$ARCHIVE" | sed 's/[[:space:]].*//')"
elif command -v sha256sum >/dev/null 2>&1; then
  GOT_SHA="$(sha256sum "$TMP/$ARCHIVE" | sed 's/[[:space:]].*//')"
else
  echo "install.sh: neither shasum nor sha256sum found" >&2
  exit 1
fi

if [ "$GOT_SHA" != "$WANT_SHA" ]; then
  echo "install.sh: SHA-256 mismatch for $ARCHIVE (got $GOT_SHA, want $WANT_SHA)" >&2
  exit 1
fi

tar -xzf "$TMP/$ARCHIVE" -C "$TMP"
mkdir -p "$INSTALL_DIR"
install -m 0755 "$TMP/tided" "$INSTALL_DIR/tided"
echo "installed verified tided $VERSION -> $INSTALL_DIR/tided"
echo "next: run '$INSTALL_DIR/tided install' to register the per-user background daemon."
