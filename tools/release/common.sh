# Shared by tools/release/*.sh: the version, the release's names and checksums. Sourced, not run.
# shellcheck shell=bash

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# Every OS/CPU a release ships, as goreleaser names the combined archives (.goreleaser.yaml, syre-archive).
# shellcheck disable=SC2034 # used by stage.sh
ALL_PLATFORMS=(darwin_amd64 darwin_arm64 linux_amd64 linux_arm64 windows_amd64 windows_arm64)

die() { echo "release: $*" >&2; exit 1; }
note() { echo "release: $*"; }

dry_run() { [[ "${SYRE_RELEASE_DRY_RUN:-}" == 1 ]]; }

# SYRE_RELEASE_DRY_RUN=1 prints every gsutil, firebase and gh command instead of running it.
run() {
  if dry_run; then
    echo "dry-run: $*"
  else
    "$@"
  fi
}

# The version being released, without the v: SYRE_RELEASE_VERSION, else the v* tag on HEAD, else (a dry run only)
# the version goreleaser wrote to dist/metadata.json, such as a snapshot's 0.5.1-SNAPSHOT-928fccf.
release_version() {
  local v
  if [[ -n "${SYRE_RELEASE_VERSION:-}" ]]; then
    v="${SYRE_RELEASE_VERSION#v}"
  elif v="$(git -C "$ROOT" describe --exact-match --tags --match 'v*' HEAD 2>/dev/null)"; then
    v="${v#v}"
  elif dry_run && [[ -f "$ROOT/dist/metadata.json" ]]; then
    v="$(sed -n 's/.*"version": *"\([^"]*\)".*/\1/p' "$ROOT/dist/metadata.json" | head -1)"
  else
    die "HEAD carries no v* tag (set SYRE_RELEASE_VERSION, or SYRE_RELEASE_DRY_RUN=1 after a goreleaser snapshot)"
  fi
  [[ "$v" =~ ^[0-9]+\.[0-9]+\.[0-9]+([-.][A-Za-z0-9]+)*$ ]] || die "not a release version: $v"
  echo "$v"
}

archive_name() {
  case "$1" in
    windows_*) echo "syre_$2_$1.zip" ;;
    *) echo "syre_$2_$1.tar.gz" ;;
  esac
}

syred_archive_name() {
  case "$1" in
    windows_*) echo "syred_$2_$1.zip" ;;
    *) echo "syred_$2_$1.tar.gz" ;;
  esac
}

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | awk '{print $1}'; else shasum -a 256 "$1" | awk '{print $1}'; fi
}

# Writes <dir>/SHA256SUMS over every regular file directly in <dir>, sorted, coreutils format.
write_sums() {
  local dir="$1" f tmp
  tmp="$(mktemp)"
  (
    cd "$dir" || exit 1
    find . -maxdepth 1 -type f ! -name 'SHA256SUMS*' | sed 's|^\./||' | LC_ALL=C sort | while read -r f; do
      printf '%s  %s\n' "$(sha256_of "$f")" "$f"
    done
  ) >"$tmp"
  mv "$tmp" "$dir/SHA256SUMS"
  chmod 644 "$dir/SHA256SUMS"
}

# Checks <dir>/SHA256SUMS: every file it lists is there and whole.
check_sums() {
  local dir="$1" hash name
  [[ -f "$dir/SHA256SUMS" ]] || die "no SHA256SUMS in $dir"
  while read -r hash name; do
    name="${name#\*}"
    [[ -f "$dir/$name" ]] || die "$dir lacks $name, which its SHA256SUMS lists"
    [[ "$(sha256_of "$dir/$name")" == "$hash" ]] || die "$dir/$name does not match its SHA256SUMS"
  done <"$dir/SHA256SUMS"
}

# A release is staged from a clean checkout whose HEAD carries v<version>; SYRE_RELEASE_DRY_RUN=1 stages any tree.
require_release_tree() {
  local version="$1"
  if dry_run; then
    note "dry run: not checking that HEAD is v$version"
    return 0
  fi
  [[ -z "$(git -C "$ROOT" status --porcelain --untracked-files=no)" ]] || die "the checkout has uncommitted changes"
  [[ "$(git -C "$ROOT" rev-parse HEAD)" == "$(git -C "$ROOT" rev-parse -q --verify "v$version^{commit}" 2>/dev/null || true)" ]] \
    || die "HEAD is not v$version: check out the release tag"
}
