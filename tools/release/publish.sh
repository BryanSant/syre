#!/usr/bin/env bash
# Signs and publishes a staged release (tools/release/stage.sh), one step at a time, in the order the installers
# need: the version tree first, the signed pointer next (the release goes live there), the installers after the
# pointer they read, the GitHub release last. Run from the checkout stage.sh ran in.
#
#   tools/release/publish.sh sign     <out> <private-key.pem>  SHA256SUMS.sig, with the key the installers trust
#   tools/release/publish.sh upload   <out>                    gs://<bucket>/syre/releases/<version>/ (rsync -d)
#   tools/release/publish.sh pointer  <out> <private-key.pem>  once every file is served as signed: latest/LATEST
#   tools/release/publish.sh verify   <out>                    the pointer and SHA256SUMS as the site serves them
#   tools/release/publish.sh hosting                           firebase deploy of hosting/public (syre.dev)
#   tools/release/publish.sh github   <out>                    SHA256SUMS(.sig) onto goreleaser's GitHub release
#   tools/release/publish.sh install-check                     curl <site>/install.sh | sh into a clean home
#
# The release key is JumpKick's, the one jk's and smaq's installers trust: the public half is RELEASE_RSA_SPKI in
# hosting/public/install.sh (and its modulus in install.ps1).
#
# Env:
#   SYRE_RELEASE_VERSION  the version (default: the v* tag on HEAD; a dry run falls back to dist/metadata.json)
#   SYRE_RELEASE_BUCKET   default jumpkick (objects go under syre/releases/)
#   SYRE_SITE             default https://syre.dev (https://syre.web.app before its DNS is live)
#   FIREBASE_PROJECT      default jkbuild
#   SYRE_GITHUB_REPO      default BryanSant/syre
#   SYRE_RELEASE_DRY_RUN  1 prints every gsutil, firebase and gh command instead of running it, and skips the
#                         checks that need the site to serve this release
#   SYRE_RELEASE_DRY_RUN_KEY  in a dry run: a throwaway private key (PEM) trusted in place of the release key, so
#                         sign, pointer and verify can be exercised without it
# Credentials are the caller's: gcloud's account must write the bucket, firebase must be logged in to the project
# (or GOOGLE_APPLICATION_CREDENTIALS name a service account that can deploy it), gh must be able to write releases.
set -euo pipefail
# shellcheck source=common.sh
source "$(dirname "$0")/common.sh"

STEP="${1:?usage: tools/release/publish.sh sign|upload|pointer|verify|hosting|github|install-check …}"
shift
VERSION="$(release_version)"
TAG="v$VERSION"
BUCKET="${SYRE_RELEASE_BUCKET:-jumpkick}"
SITE="${SYRE_SITE:-https://syre.dev}"
SITE="${SITE%/}"
RELEASES="$SITE/releases"
GS="gs://$BUCKET/syre/releases"
REPO="${SYRE_GITHUB_REPO:-BryanSant/syre}"
INSTALL_SH="$ROOT/hosting/public/install.sh"
INSTALL_PS1="$ROOT/hosting/public/install.ps1"

need_tree() {
  [[ -f "$1/$VERSION/SHA256SUMS" ]] || die "no staged tree at $1/$VERSION (tools/release/stage.sh)"
}

spki_of() { sed -n 's/^[[:space:]]*RELEASE_RSA_SPKI="\([A-Za-z0-9+/=]*\)".*/\1/p' "$INSTALL_SH" | head -1; }
# shellcheck disable=SC2016 # $ReleaseRsaModulus is PowerShell text matched literally
modulus_of() { sed -n "s/^[[:space:]]*\$ReleaseRsaModulus = '\([A-Za-z0-9+/=]*\)'.*/\1/p" "$INSTALL_PS1" | head -1; }

# The public key the installers trust, as PEM. A dry run may stand a throwaway key in for it
# (SYRE_RELEASE_DRY_RUN_KEY): nothing it signs leaves the machine.
trusted_spki() {
  if dry_run && [[ -n "${SYRE_RELEASE_DRY_RUN_KEY:-}" ]]; then
    openssl pkey -in "$SYRE_RELEASE_DRY_RUN_KEY" -pubout -outform DER 2>/dev/null | openssl base64 -A
  else
    spki_of
  fi
}
trusted_pem() {
  local spki
  spki="$(trusted_spki)"
  [[ -n "$spki" ]] || die "no RELEASE_RSA_SPKI in $INSTALL_SH"
  printf -- '-----BEGIN PUBLIC KEY-----\n%s\n-----END PUBLIC KEY-----\n' "$(printf '%s' "$spki" | fold -w 64)" >"$1"
}

# install.sh's SPKI and install.ps1's modulus must be the same key.
keys_agree() {
  local mod
  mod="$(printf -- '-----BEGIN PUBLIC KEY-----\n%s\n-----END PUBLIC KEY-----\n' "$(spki_of | fold -w 64)" \
    | openssl rsa -pubin -noout -modulus 2>/dev/null | sed 's/^Modulus=//' | tr '[:upper:]' '[:lower:]')"
  [[ -n "$mod" && "$mod" == "$(modulus_of | openssl base64 -d -A | od -An -v -tx1 | tr -d ' \n')" ]] \
    || die "install.sh's RELEASE_RSA_SPKI and install.ps1's \$ReleaseRsaModulus are not the same key"
}

# Refuses a signing key whose public half is not the one the installers trust.
key_matches() {
  local key="$1" signing
  [[ -f "$key" ]] || die "no private key at $key"
  signing="$(openssl pkey -in "$key" -pubout -outform DER 2>/dev/null | openssl base64 -A)"
  [[ -n "$signing" && "$signing" == "$(trusted_spki)" ]] \
    || die "$key is not the release key the installers trust (RELEASE_RSA_SPKI in hosting/public/install.sh)"
  [[ "$signing" == "$(spki_of)" ]] || note "dry run: signing with $SYRE_RELEASE_DRY_RUN_KEY, not the release key"
}

# <file>.sig: RSA/SHA-256 PKCS#1 v1.5 over <file>'s exact bytes, base64 on one line.
sign_file() {
  local file="$1" key="$2" bin
  bin="$(mktemp)"
  openssl dgst -sha256 -sign "$key" -out "$bin" "$file"
  { openssl base64 -A -in "$bin"; printf '\n'; } >"$file.sig"
  rm -f "$bin"
}

# Checks <sig> (base64) over <file> against the trusted key.
verify_file() {
  local file="$1" sig="$2" pem bin
  pem="$(mktemp)"; bin="$(mktemp)"
  trusted_pem "$pem"
  tr -d '\r\n' <"$sig" | openssl base64 -d -A >"$bin"
  openssl dgst -sha256 -verify "$pem" -signature "$bin" "$file" >/dev/null || { rm -f "$pem" "$bin"; die "$sig does not verify"; }
  rm -f "$pem" "$bin"
}

floor_of() { sed -n 's/^[[:space:]]*RELEASE_FLOOR="\([^"]*\)".*/\1/p' "$INSTALL_SH" | head -1; }
# shellcheck disable=SC2016 # $ReleaseFloor is PowerShell text matched literally
ps_floor_of() { sed -n 's/^[[:space:]]*\$ReleaseFloor = "\([^"]*\)".*/\1/p' "$INSTALL_PS1" | head -1; }
version_le() { [[ "$(printf '%s\n%s\n' "$1" "$2" | sort -V | head -1)" == "$1" ]]; }

case "$STEP" in
  sign)
    OUT="${1:?usage: publish.sh sign <out> <private-key.pem>}"; KEY="${2:?private key}"
    need_tree "$OUT"
    keys_agree
    key_matches "$KEY"
    check_sums "$OUT/$VERSION"
    sign_file "$OUT/$VERSION/SHA256SUMS" "$KEY"
    verify_file "$OUT/$VERSION/SHA256SUMS" "$OUT/$VERSION/SHA256SUMS.sig"
    note "signed $OUT/$VERSION/SHA256SUMS"
    ;;
  upload)
    OUT="${1:?usage: publish.sh upload <out>}"
    need_tree "$OUT"
    [[ -f "$OUT/$VERSION/SHA256SUMS.sig" ]] || die "$OUT/$VERSION is unsigned: run the sign step first"
    verify_file "$OUT/$VERSION/SHA256SUMS" "$OUT/$VERSION/SHA256SUMS.sig"
    check_sums "$OUT/$VERSION"
    note "gcloud account $(gcloud config get-value account 2>/dev/null || echo '?')"
    run gsutil -m rsync -r -d "$OUT/$VERSION/" "$GS/$VERSION/"
    want="$(find "$OUT/$VERSION" -maxdepth 1 -type f | wc -l | tr -d ' ')"
    if dry_run; then
      echo "dry-run: expect $want objects under $GS/$VERSION/"
    else
      got="$(gsutil ls "$GS/$VERSION/" | wc -l | tr -d ' ')"
      [[ "$got" == "$want" ]] || die "$GS/$VERSION/ holds $got objects, the tree $want"
      note "$GS/$VERSION/ holds the tree's $want objects"
    fi
    ;;
  pointer)
    OUT="${1:?usage: publish.sh pointer <out> <private-key.pem>}"; KEY="${2:?private key}"
    need_tree "$OUT"
    key_matches "$KEY"
    # The pointer makes the release live, so it moves only once the site serves every file of the version
    # directory, and the sums and their signature byte for byte.
    t="$(mktemp -d)"; trap 'rm -rf "$t"' EXIT
    if ! dry_run; then
      for f in "$OUT/$VERSION"/*; do
        name="$(basename "$f")"
        curl -fsSL "$RELEASES/$VERSION/$name" -o "$t/$name" || die "$RELEASES/$VERSION/$name is not served: not moving the pointer"
      done
      for name in SHA256SUMS SHA256SUMS.sig; do
        cmp -s "$t/$name" "$OUT/$VERSION/$name" || die "the served $name is not this tree's: not moving the pointer"
      done
      check_sums "$t"
      note "$SITE serves every file of $VERSION, as signed"
    fi
    mkdir -p "$OUT/latest"
    printf 'version %s\nissued %s\n' "$VERSION" "$(date +%s)" >"$t/body"
    sign_file "$t/body" "$KEY"
    verify_file "$t/body" "$t/body.sig"
    { cat "$t/body"; printf 'signature %s\n' "$(tr -d '\r\n' <"$t/body.sig")"; } >"$OUT/latest/LATEST"
    printf '%s\n' "$VERSION" >"$OUT/latest/VERSION"
    run gsutil -h "Cache-Control:no-cache,max-age=0" cp "$OUT/latest/LATEST" "$GS/latest/LATEST"
    run gsutil -h "Cache-Control:no-cache,max-age=0" cp "$OUT/latest/VERSION" "$GS/latest/VERSION"
    note "the pointer names $VERSION: the release is live"
    ;;
  verify)
    OUT="${1:?usage: publish.sh verify <out>}"
    need_tree "$OUT"
    t="$(mktemp -d)"; trap 'rm -rf "$t"' EXIT
    if dry_run; then
      # What the site would serve: the tree and the pointer just written.
      [[ -f "$OUT/latest/LATEST" ]] || die "no $OUT/latest/LATEST: run the pointer step first"
      cp "$OUT/latest/LATEST" "$t/LATEST"
      cp "$OUT/$VERSION/SHA256SUMS" "$t/SHA256SUMS"
      note "dry run: checking $OUT's pointer and sums, not $SITE's"
    else
      curl -fsSL "$RELEASES/latest/LATEST?nocache=$RANDOM" -o "$t/LATEST"
      curl -fsSL "$RELEASES/$VERSION/SHA256SUMS" -o "$t/SHA256SUMS"
    fi
    head -n 2 "$t/LATEST" >"$t/body"
    sed -n '3s/^signature //p' "$t/LATEST" >"$t/body.sig"
    verify_file "$t/body" "$t/body.sig"
    served="$(sed -n '1s/^version //p' "$t/LATEST")"
    [[ "$served" == "$VERSION" ]] || die "the served pointer names $served, not $VERSION"
    cmp -s "$t/SHA256SUMS" "$OUT/$VERSION/SHA256SUMS" || die "the served SHA256SUMS is not the signed one"
    verify_file "$OUT/$VERSION/SHA256SUMS" "$OUT/$VERSION/SHA256SUMS.sig"
    note "$SITE serves $VERSION, signed, with this tree's SHA256SUMS"
    ;;
  hosting)
    # The installers refuse a pointer older than their floor, so they go up only once the served pointer has
    # reached it. Before the first release there is no pointer: the site deploys, and the installers say so.
    keys_agree
    floor="$(floor_of)"; ps_floor="$(ps_floor_of)"
    [[ -n "$floor" && "$floor" == "$ps_floor" ]] || die "install.sh's floor ($floor) and install.ps1's ($ps_floor) differ"
    t="$(mktemp -d)"; trap 'rm -rf "$t"' EXIT
    if curl -fsSL "$RELEASES/latest/LATEST?nocache=$RANDOM" -o "$t/LATEST" 2>/dev/null; then
      served="$(sed -n '1s/^version //p' "$t/LATEST")"
      version_le "$floor" "$served" \
        || die "the served pointer names $served, older than the installers' floor $floor: publish the pointer first"
    else
      note "$RELEASES/latest/LATEST is not served yet: the installers will say no release is published until one is"
    fi
    deploy=(npx --yes firebase-tools@15.30.2 deploy --only hosting --project "${FIREBASE_PROJECT:-jkbuild}" --non-interactive)
    (cd "$ROOT" && run "${deploy[@]}")
    ;;
  github)
    # goreleaser made the release (archives, checksums.txt, packages, the installers); this adds the signed sums,
    # so the GitHub release can be checked the same way. Without one (goreleaser skipped), it makes it from the tree.
    OUT="${1:?usage: publish.sh github <out>}"
    need_tree "$OUT"
    [[ -f "$OUT/$VERSION/SHA256SUMS.sig" ]] || die "$OUT/$VERSION is unsigned"
    if dry_run; then
      run gh release upload "$TAG" "$OUT/$VERSION/SHA256SUMS" "$OUT/$VERSION/SHA256SUMS.sig" --repo "$REPO" --clobber
    else
      git -C "$ROOT" ls-remote --exit-code --tags origin "refs/tags/$TAG" >/dev/null || die "$TAG is not pushed"
      if gh release view "$TAG" --repo "$REPO" >/dev/null 2>&1; then
        gh release upload "$TAG" "$OUT/$VERSION/SHA256SUMS" "$OUT/$VERSION/SHA256SUMS.sig" --repo "$REPO" --clobber
      else
        prerelease=()
        [[ "$VERSION" == *-* ]] && prerelease=(--prerelease)
        gh release create "$TAG" "$OUT/$VERSION"/* --repo "$REPO" --title "Syre $VERSION" --generate-notes \
          ${prerelease[@]+"${prerelease[@]}"}
      fi
    fi
    note "the GitHub release $TAG carries SHA256SUMS and its signature"
    ;;
  install-check)
    # What a new user runs, from a clean home: the hosted installer, the served pointer, this version. The binaries
    # only (SYRE_NO_SETUP=1): a release machine's own Syre setup is left alone.
    s="$(mktemp -d "${TMPDIR:-/var/tmp}/syre-install-check.XXXXXX")"; trap 'rm -rf "$s"' EXIT
    mkdir -p "$s/home"
    if dry_run; then
      echo "dry-run: curl -fsSL $SITE/install.sh | SYRE_SITE=$SITE SYRE_NO_SETUP=1 sh, expecting syre $VERSION"
      exit 0
    fi
    curl -fsSL "$SITE/install.sh" -o "$s/install.sh"
    env HOME="$s/home" SYRE_SITE="$SITE" SYRE_NO_SETUP=1 SYRE_INSTALL_DIR="$s/bin" \
      sh "$s/install.sh" </dev/null >"$s/install.log" 2>&1 || { cat "$s/install.log" >&2; die "the hosted installer failed from a clean home"; }
    got="$("$s/bin/syre" --version)"
    [[ "$got" == *" $VERSION" ]] || die "a clean install reports '$got', not syre $VERSION"
    "$s/bin/syred" --version
    note "curl $SITE/install.sh | sh from a clean home installs syre $VERSION"
    ;;
  *) die "unknown step $STEP" ;;
esac
