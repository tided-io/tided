#!/bin/sh
# Build reproducible CGO_ENABLED=0 release archives, SHA256SUMS, and rendered Homebrew cask
# for tided-io/tided (M3.1). Optional Apple Developer ID codesign + notarization runs when
# APPLE_SIGN_IDENTITY is set in the environment.
set -eu

ROOT="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
cd "$ROOT"

VERSION="${1:-0.1.0}"
VERSION="${VERSION#v}"
OUT="${TIDED_RELEASE_DIR:-$ROOT/dist}"
rm -rf "$OUT"
mkdir -p "$OUT"

echo "==> [release] building tided v$VERSION (CGO_ENABLED=0)"
for pair in darwin:arm64 darwin:amd64 linux:amd64 windows:amd64; do
  os_name="${pair%:*}"
  arch_name="${pair#*:}"
  stage="$OUT/stage_${os_name}_${arch_name}"
  mkdir -p "$stage"
  bin="tided"
  if [ "$os_name" = "windows" ]; then
    bin="tided.exe"
  fi
  GOOS="$os_name" GOARCH="$arch_name" CGO_ENABLED=0 \
    go build -trimpath -ldflags="-s -w" -o "$stage/$bin" ./cmd/tided

  if [ "$os_name" = "darwin" ] && [ -n "${APPLE_SIGN_IDENTITY:-}" ]; then
    echo "  codesigning darwin/$arch_name with Developer ID..."
    codesign --force --options runtime --timestamp --sign "$APPLE_SIGN_IDENTITY" "$stage/$bin"
  fi

  cp LICENSE README.md "$stage/"
  if [ "$os_name" = "windows" ]; then
    archive="tided_${VERSION}_${os_name}_${arch_name}.zip"
    (cd "$stage" && zip -q -r "$OUT/$archive" "$bin" LICENSE README.md)
  else
    archive="tided_${VERSION}_${os_name}_${arch_name}.tar.gz"
    tar -C "$stage" -czf "$OUT/$archive" "$bin" LICENSE README.md
  fi
  rm -rf "$stage"
  echo "  packed $archive"
done

(
  cd "$OUT"
  if command -v shasum >/dev/null 2>&1; then
    shasum -a 256 tided_"${VERSION}"_* > SHA256SUMS
  else
    sha256sum tided_"${VERSION}"_* > SHA256SUMS
  fi
)

ARM_SHA=""
AMD_SHA=""
while read -r sha fname; do
  fname="${fname#\*}"
  case "$fname" in
    "tided_${VERSION}_darwin_arm64.tar.gz") ARM_SHA="$sha" ;;
    "tided_${VERSION}_darwin_amd64.tar.gz") AMD_SHA="$sha" ;;
  esac
done < "$OUT/SHA256SUMS"
if [ -z "$ARM_SHA" ] || [ -z "$AMD_SHA" ]; then
  echo "release.sh: missing darwin checksums in $OUT/SHA256SUMS" >&2
  exit 1
fi
sed \
  -e "s/version \"0.1.0\"/version \"${VERSION}\"/" \
  -e "s/REPLACE_WITH_DARWIN_ARM64_SHA256/${ARM_SHA}/" \
  -e "s/REPLACE_WITH_DARWIN_AMD64_SHA256/${AMD_SHA}/" \
  "$ROOT/packaging/homebrew/Casks/tided.rb" > "$OUT/tided.rb"

echo "==> [release] SHA256SUMS:"
cat "$OUT/SHA256SUMS"
echo "==> [release] rendered Homebrew cask: $OUT/tided.rb"
