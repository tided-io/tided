#!/bin/sh
# Build reproducible CGO_ENABLED=0 release archives, SHA256SUMS, and rendered Homebrew
# cask + source-formula templates for tided-io/tided (M3.1).
# Needs go, tar, zip and python3 (python3 reads the archives back before they are summed).
#
# Optional macOS signing & notarization:
#   APPLE_SIGN_IDENTITY="Developer ID Application: <Org> (<TEAMID>)"
#   APPLE_NOTARY_PROFILE="tided-notary"   # created via `xcrun notarytool store-credentials`
set -eu

ROOT="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
cd "$ROOT"

VERSION="${1:-0.1.0}"
VERSION="${VERSION#v}"
OUT="${TIDED_RELEASE_DIR:-$ROOT/dist}"
rm -rf "$OUT"
mkdir -p "$OUT"

# Tar members are written as root:root with no extended attributes or resource-fork files, and
# zip members without extra attributes, so the builder's account name stays out of what is
# published. A member keeps its mode and time. The check below reads the tar archives back for
# owner, extended headers and member names, and the zip for member names.
if tar --version 2>/dev/null | grep -q bsdtar; then
  TAR_NEUTRAL="--uid 0 --gid 0 --uname root --gname root --no-xattrs --no-mac-metadata"
else
  TAR_NEUTRAL="--owner=0 --group=0 --numeric-owner"
fi
COPYFILE_DISABLE=1
export COPYFILE_DISABLE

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
    codesign --verify --strict --verbose=2 "$stage/$bin"
    if [ -n "${APPLE_NOTARY_PROFILE:-}" ]; then
      echo "  submitting darwin/$arch_name to Apple notarization service..."
      notary_zip="$OUT/notary_${os_name}_${arch_name}.zip"
      ditto -c -k --keepParent "$stage/$bin" "$notary_zip"
      xcrun notarytool submit "$notary_zip" --keychain-profile "$APPLE_NOTARY_PROFILE" --wait
      rm -f "$notary_zip"
    fi
  fi

  cp LICENSE NOTICE README.md "$stage/"
  if [ "$os_name" = "windows" ]; then
    archive="tided_${VERSION}_${os_name}_${arch_name}.zip"
    (cd "$stage" && zip -q -X -r "$OUT/$archive" "$bin" LICENSE NOTICE README.md)
  else
    archive="tided_${VERSION}_${os_name}_${arch_name}.tar.gz"
    # shellcheck disable=SC2086 # TAR_NEUTRAL is a list of flags
    tar $TAR_NEUTRAL -C "$stage" -czf "$OUT/$archive" "$bin" LICENSE NOTICE README.md
  fi
  rm -rf "$stage"
  echo "  packed $archive"
done

echo "==> [release] checking archive members"
python3 - "$OUT" <<'PY'
import glob, os, sys, tarfile, zipfile

out = sys.argv[1]
want = {"tided", "tided.exe", "LICENSE", "NOTICE", "README.md"}
bad = []
for path in sorted(glob.glob(os.path.join(out, "tided_*"))):
    name = os.path.basename(path)
    if path.endswith(".tar.gz"):
        with tarfile.open(path) as tar:
            for m in tar.getmembers():
                if m.name not in want:
                    bad.append(f"{name}: unexpected member {m.name}")
                if (m.uid, m.gid) != (0, 0) or m.uname not in ("", "root") or m.gname not in ("", "root"):
                    bad.append(f"{name}: {m.name} is owned by {m.uname or m.uid}:{m.gname or m.gid}, want root:root")
                if m.pax_headers:
                    bad.append(f"{name}: {m.name} carries extended headers {sorted(m.pax_headers)}")
    else:
        with zipfile.ZipFile(path) as z:
            for n in z.namelist():
                if n not in want:
                    bad.append(f"{name}: unexpected member {n}")
for line in bad:
    print("release.sh: " + line, file=sys.stderr)
sys.exit(1 if bad else 0)
PY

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
