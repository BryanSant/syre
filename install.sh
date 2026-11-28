#!/bin/sh
# Syre installer for Linux and macOS (SYR-V6SGC).
#
#   curl -fsSL https://github.com/BryanSant/syre/releases/latest/download/install.sh | sh
#   curl -fsSL .../install.sh | sh -s -- --no-open      # arguments go to `syre setup`
#
# It downloads the release archive for this OS and CPU, checks its SHA-256 against the
# release's checksums.txt, and runs `syre setup` from it, which installs syre and syred
# for this user, starts the hub and this machine's syred at logon and adds the app
# launcher. Run it again to upgrade in place. It needs no root and no sudo.
#
# Environment:
#   SYRE_VERSION=v1.2.3   install that release instead of the latest
#   SYRE_NO_SETUP=1       only install the binaries, don't run `syre setup`
#   SYRE_INSTALL_DIR=dir  with SYRE_NO_SETUP=1: install the binaries there instead of
#                         setup's place (~/.local/bin, ~/Applications/Syre.app/Contents/MacOS)
#   SYRE_DOWNLOAD_URL=url fetch the release files from url/ (a mirror, or a local
#                         snapshot release in tests) instead of GitHub
#
# The whole script is one function, called on the last line, so a download cut off
# part-way runs nothing.

set -u

syre_install() {
	repo="BryanSant/syre"

	say() { printf 'syre-install: %s\n' "$*" >&2; }
	die() {
		say "error: $*"
		exit 1
	}
	have() { command -v "$1" >/dev/null 2>&1; }

	# download URL FILE
	if have curl; then
		download() { curl -fsSL --retry 3 --proto '=https,http' -o "$2" "$1"; }
	elif have wget; then
		download() { wget -q -O "$2" "$1"; }
	else
		die "needs curl or wget to download Syre"
	fi

	# sha256 FILE: prints the hex digest.
	if have sha256sum; then
		sha256() { sha256sum "$1" | cut -d ' ' -f 1; }
	elif have shasum; then
		sha256() { shasum -a 256 "$1" | cut -d ' ' -f 1; }
	elif have openssl; then
		sha256() { openssl dgst -sha256 -r "$1" | cut -d ' ' -f 1; }
	else
		die "needs sha256sum, shasum or openssl to verify the download"
	fi
	have tar || die "needs tar to unpack the download"

	case "$(uname -s)" in
	Linux) os=linux ;;
	Darwin) os=darwin ;;
	*) die "unsupported OS $(uname -s): this installer is for Linux and macOS (install.ps1 is for Windows)" ;;
	esac
	case "$(uname -m)" in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) die "unsupported CPU $(uname -m): Syre is built for amd64 and arm64" ;;
	esac
	if [ "$os" = darwin ] && [ "$arch" = amd64 ] &&
		[ "$(sysctl -n sysctl.proc_translated 2>/dev/null)" = 1 ]; then
		arch=arm64 # a shell under Rosetta on Apple silicon
	fi

	no_setup=
	case "${SYRE_NO_SETUP:-}" in
	"" | 0 | false | no) ;;
	*) no_setup=1 ;;
	esac
	if [ -n "${SYRE_INSTALL_DIR:-}" ] && [ -z "$no_setup" ]; then
		die "SYRE_INSTALL_DIR works only with SYRE_NO_SETUP=1: syre setup installs into its own per-user place"
	fi

	version="${SYRE_VERSION:-}"
	if [ -n "${SYRE_DOWNLOAD_URL:-}" ]; then
		base="${SYRE_DOWNLOAD_URL%/}"
	elif [ -n "$version" ]; then
		case "$version" in v*) ;; *) version="v$version" ;; esac
		base="https://github.com/$repo/releases/download/$version"
	else
		base="https://github.com/$repo/releases/latest/download"
	fi

	tmp=$(mktemp -d "${TMPDIR:-/var/tmp}/syre-install.XXXXXX") || die "cannot create a temp directory in ${TMPDIR:-/var/tmp}"
	trap 'rm -rf "$tmp"' EXIT
	trap 'exit 130' INT TERM

	say "fetching $base/checksums.txt"
	download "$base/checksums.txt" "$tmp/checksums.txt" || die "cannot download $base/checksums.txt"

	# The release's archive for this platform, named in checksums.txt: syre_<ver>_<os>_<arch>.tar.gz
	# (so the latest release needs no API call to find its version).
	line=$(grep -E "^[0-9a-f]{64}  syre_[^_ ]+_${os}_${arch}\.tar\.gz\$" "$tmp/checksums.txt" | head -n 1)
	[ -n "$line" ] || die "the release at $base has no archive for $os/$arch"
	want=${line%% *}
	archive=${line##* }

	say "downloading $archive"
	download "$base/$archive" "$tmp/$archive" || die "cannot download $base/$archive"
	have_sum=$(sha256 "$tmp/$archive")
	if [ "$have_sum" != "$want" ]; then
		die "checksum mismatch for $archive: expected $want, got $have_sum. The download is corrupt or was tampered with; nothing was installed"
	fi
	say "verified SHA-256 of $archive"

	# Signature check goes here once releases are signed (SYR-JJFHE macOS notarization):
	# verify the archive's signature before unpacking or running anything from it.

	if ! { mkdir "$tmp/x" && tar -xzf "$tmp/$archive" -C "$tmp/x"; }; then
		die "cannot unpack $archive"
	fi
	for f in syre syred; do
		[ -f "$tmp/x/$f" ] || die "$archive has no $f"
		chmod 755 "$tmp/x/$f"
	done
	if [ "$os" = darwin ] && have xattr; then
		# Only now that the checksum matched: don't let Gatekeeper block what we verified.
		xattr -dr com.apple.quarantine "$tmp/x" 2>/dev/null || true
	fi

	if [ -z "$no_setup" ]; then
		# setup copies syre and syred from here to their stable place, and restarts the
		# hub and syred when they changed: that is the upgrade.
		say "running syre setup $*"
		"$tmp/x/syre" setup "$@" || die "syre setup failed (exit $?)"
		return 0
	fi

	dir="${SYRE_INSTALL_DIR:-}"
	if [ -z "$dir" ]; then
		[ -n "${HOME:-}" ] || die "HOME is not set"
		if [ "$os" = darwin ]; then
			dir="$HOME/Applications/Syre.app/Contents/MacOS"
		else
			dir="$HOME/.local/bin"
		fi
	fi
	mkdir -p "$dir" || die "cannot create $dir"
	for f in syre syred; do
		# Copy then rename, so a running syre or syred keeps running.
		if ! { cp "$tmp/x/$f" "$dir/.$f.install-tmp" && mv -f "$dir/.$f.install-tmp" "$dir/$f"; }; then
			die "cannot install $dir/$f"
		fi
	done
	say "installed syre and syred ($("$dir/syre" --version 2>/dev/null | head -n 1)) in $dir"
	case ":${PATH:-}:" in
	*":$dir:"*) ;;
	*) say "note: $dir is not on your PATH" ;;
	esac
	say "run \`$dir/syre setup\` to start them at logon (and restart running ones on the new binaries)"
}

syre_install "$@"
