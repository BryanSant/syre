#!/bin/sh
# Runs install.sh against the fake releases from make_releases.py, as an ordinary user.
#
#   install-sh-test.sh BASE_URL [syre setup args...]
#
# BASE_URL serves make_releases.py's OUT (v1/, v2/, bad/, badsig/, old/, empty/). The setup args go to every
# install (containers without systemd pass --no-service; all pass --no-open).
set -eu

base=${1:?usage: install-sh-test.sh BASE_URL [setup args...]}
shift

pass() { printf 'PASS: %s\n' "$*"; }
fail() {
	printf 'FAIL: %s\n' "$*" >&2
	exit 1
}
fetch() {
	if command -v curl >/dev/null 2>&1; then curl -fsSL "$1"; else wget -qO- "$1"; fi
}
sha() {
	if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d ' ' -f 1
}

case "$(uname -s)" in
Darwin) bindir="$HOME/Applications/Syre.app/Contents/MacOS" ;;
*) bindir="$HOME/.local/bin" ;;
esac
[ "$(id -u)" != 0 ] || fail "run this as an ordinary user, not root"
scratch=$(mktemp -d "${TMPDIR:-/var/tmp}/syre-install-test.XXXXXX")
trap 'rm -rf "$scratch"' EXIT

# 1. A checksum mismatch aborts before anything is installed.
if out=$(fetch "$base/bad/install.sh" | SYRE_DOWNLOAD_URL="$base/bad" sh -s -- "$@" 2>&1); then
	printf '%s\n' "$out"
	fail "install with a bad checksum succeeded"
fi
printf '%s\n' "$out"
printf '%s\n' "$out" | grep -q "checksum mismatch" || fail "no clear checksum mismatch message"
[ ! -e "$bindir/syre" ] || fail "a bad checksum still installed $bindir/syre"
pass "checksum mismatch aborts and installs nothing"

# expect_refusal ROOT MESSAGE WHAT: installing from ROOT fails with MESSAGE and installs nothing.
expect_refusal() {
	# No setup arguments: it must stop before setup runs.
	if out=$(fetch "$base/$1/install.sh" | SYRE_DOWNLOAD_URL="$base/$1" sh -s -- --no-service --no-open 2>&1); then
		printf '%s\n' "$out"
		fail "install from $1 succeeded"
	fi
	printf '%s\n' "$out"
	printf '%s\n' "$out" | grep -q "$2" || fail "no clear message for $3"
	[ ! -e "$bindir/syre" ] || fail "$3 still installed $bindir/syre"
	pass "$3 aborts and installs nothing"
}

# 1b. SHA256SUMS signed by another key, a pointer below the installer's floor, and a
#     site with nothing published yet.
expect_refusal badsig "signature does not verify against Syre's release key" "a bad SHA256SUMS signature"
expect_refusal old "older than the" "a rolled-back pointer"
expect_refusal empty "no Syre release has been published" "a site with no release"

# 2. SYRE_INSTALL_DIR needs SYRE_NO_SETUP.
if SYRE_INSTALL_DIR="$scratch/nope" SYRE_DOWNLOAD_URL="$base/v1" sh -c "$(fetch "$base/v1/install.sh")" 2>"$scratch/err"; then
	fail "SYRE_INSTALL_DIR without SYRE_NO_SETUP was accepted"
fi
grep -q "SYRE_NO_SETUP" "$scratch/err" || fail "no clear SYRE_INSTALL_DIR message: $(cat "$scratch/err")"
pass "SYRE_INSTALL_DIR without SYRE_NO_SETUP is refused"

# 3. SYRE_NO_SETUP=1 installs the binaries only.
fetch "$base/v1/install.sh" | SYRE_NO_SETUP=1 SYRE_INSTALL_DIR="$scratch/bin" SYRE_DOWNLOAD_URL="$base/v1" sh
"$scratch/bin/syre" --version
"$scratch/bin/syred" --version
[ ! -e "$bindir/syre" ] || fail "SYRE_NO_SETUP=1 ran setup"
pass "SYRE_NO_SETUP=1 installs syre and syred only"

# 4. The real thing: install and set up v1.
fetch "$base/v1/install.sh" | SYRE_DOWNLOAD_URL="$base/v1" sh -s -- "$@" | tee "$scratch/v1.log"
grep -q "Syre is set up" "$scratch/v1.log" || fail "setup did not finish"
[ -x "$bindir/syre" ] && [ -x "$bindir/syred" ] || fail "no syre/syred in $bindir"
"$bindir/syre" setup --status "$@"
pass "install.sh sets Syre up"

# 5. Running it again changes nothing.
fetch "$base/v1/install.sh" | SYRE_DOWNLOAD_URL="$base/v1" sh -s -- "$@" | tee "$scratch/again.log"
grep -q "Everything is already set up" "$scratch/again.log" || fail "a second run changed something"
pass "a second run is a no-op"

# 6. A newer release upgrades in place.
v1=$(sha "$bindir/syre")
fetch "$base/v2/install.sh" | SYRE_DOWNLOAD_URL="$base/v2" sh -s -- "$@" | tee "$scratch/v2.log"
grep -q "update .* $bindir/syre " "$scratch/v2.log" || fail "the upgrade did not update syre"
[ "$(sha "$bindir/syre")" != "$v1" ] || fail "syre is unchanged after the upgrade"
"$bindir/syre" setup --status "$@"
pass "a newer release upgrades in place"

# 7. Clean up after ourselves.
"$bindir/syre" uninstall --purge
[ ! -e "$bindir/syre" ] || fail "uninstall left $bindir/syre"
pass "uninstall --purge removes it"
