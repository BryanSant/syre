#!/usr/bin/env bash
# Lays out a goreleaser build as the release tree the installers read, unsigned:
#
#   tools/release/stage.sh <dist-dir> <out-dir>
#
# <dist-dir> is goreleaser's dist/ (`goreleaser release --clean`, or `--snapshot` for a dry run). From the checkout
# of the release tag (SYRE_RELEASE_DRY_RUN=1 stages any tree). It writes <out-dir>/<version>/:
#   syre_<version>_<os>_<arch>.tar.gz   (windows: .zip) syre and syred side by side, what `syre setup` installs from
#   syred_<version>_<os>_<arch>.tar.gz  (windows: .zip) syred alone, what a syred updates from
#   SHA256SUMS                          unsigned: tools/release/publish.sh sign signs it
# Each archive is checked against goreleaser's checksums.txt on the way, so the tree is the build, byte for byte.
set -euo pipefail
# shellcheck source=common.sh
source "$(dirname "$0")/common.sh"

DIST="${1:?usage: tools/release/stage.sh <dist-dir> <out-dir>}"
OUT="${2:?usage: tools/release/stage.sh <dist-dir> <out-dir>}"
DIST="$(cd "$DIST" && pwd)"
OUT="$(mkdir -p "$OUT" && cd "$OUT" && pwd)"
VERSION="$(release_version)"
require_release_tree "$VERSION"
[[ -f "$DIST/checksums.txt" ]] || die "no checksums.txt in $DIST: run goreleaser first"
if [[ -f "$DIST/metadata.json" ]]; then
  built="$(sed -n 's/.*"version": *"\([^"]*\)".*/\1/p' "$DIST/metadata.json" | head -1)"
  [[ "$built" == "$VERSION" ]] || die "$DIST was built as $built, not $VERSION"
fi

TREE="$OUT/$VERSION"
rm -rf "$TREE"
mkdir -p "$TREE"
for p in "${ALL_PLATFORMS[@]}"; do
  for name in "$(archive_name "$p" "$VERSION")" "$(syred_archive_name "$p" "$VERSION")"; do
    [[ -f "$DIST/$name" ]] || die "$DIST lacks $name"
    want="$(awk -v n="$name" '$2 == n { print $1 }' "$DIST/checksums.txt")"
    [[ -n "$want" && "$(sha256_of "$DIST/$name")" == "$want" ]] || die "$DIST/$name does not match goreleaser's checksums.txt"
    cp "$DIST/$name" "$TREE/"
    chmod 644 "$TREE/$name"
  done
done
write_sums "$TREE"
note "release tree: $TREE"
cat "$TREE/SHA256SUMS"
note "next: tools/release/publish.sh sign $OUT <release-key.pem>"
