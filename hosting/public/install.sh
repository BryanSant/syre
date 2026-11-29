#!/bin/sh
# Syre installer for Linux and macOS (SYR-V6SGC, SYR-G6163).
#
#   curl -fsSL https://syre.dev/install.sh | sh
#   curl -fsSL https://syre.dev/install.sh | sh -s -- --no-open    # arguments go to `syre setup`
#
# It reads the signed latest-release pointer, downloads that release's SHA256SUMS and
# checks its signature against JumpKick's release key (RELEASE_RSA_SPKI below), checks the
# archive for this OS and CPU against SHA256SUMS, and only then runs `syre setup` from it.
# setup installs syre and syred for this user, starts the hub and this machine's syred at
# logon and adds the app launcher. Run it again to upgrade in place. It needs no root and
# no sudo, and it needs openssl to check the signature.
#
# Environment:
#   SYRE_VERSION=1.2.3     install that release instead of the latest
#   SYRE_NO_SETUP=1        only install the binaries, don't run `syre setup`
#   SYRE_INSTALL_DIR=dir   with SYRE_NO_SETUP=1: install the binaries there instead of
#                          setup's place (~/.local/bin, ~/Applications/Syre.app/Contents/MacOS)
#   SYRE_SITE=url          the site whose /releases to read (default https://syre.dev,
#                          falling back to https://syre.web.app when syre.dev is unreachable)
#   SYRE_DOWNLOAD_URL=url  the releases directory itself (a mirror, or a local test
#                          server); default $SYRE_SITE/releases. https:// only, except
#                          http:// on loopback and file:/// for a mirror on disk
#
# Every download is authenticated by the signature before anything from it runs; a
# mirror can withhold a release but cannot change one.
#
# The whole script is one function, called on the last line, so a download cut off
# part-way runs nothing.

set -u

syre_install() {
	# JumpKick's release key, the one jk's and smaq's installers trust: SHA256SUMS and the
	# latest-release pointer are signed with it (RSA-3072, SHA-256, PKCS#1 v1.5).
	RELEASE_RSA_SPKI="MIIBojANBgkqhkiG9w0BAQEFAAOCAY8AMIIBigKCAYEA2t27ZGJXSS9btuDOBzZN04fq8qcp9Ej/tNbmCpCo10Y6wjcQQY8sJfva4zqvhdZNZz/OEYvwePuZIkTVwmrCOU5jKHeHpP/9m9gYTx7DKr7o5koU/26UOi8kII2LfgU7J5iaYkVR3jUX54lGfXJbNJo2VY7aFRPojW+aCBAI7O0GbQ2h60HK12ltdIk3yomWbBpEYs7XTCScU+jAz2RKpznX966Ue9Obhw5r1/hDITBLbCSEChjsVXwx1343k17xXVgreO8X+gwrwBDw9MwSIpGg5LwJ7enLpW6ua8sfLRnjhyyeBJ+RMrc30KVHfPsgYuSvlF1iCcokM8JJBOK7XGKQSszUn2D/fPC5xjOmDT/4K6c0GnSmybSfzL6zUa5ShIkuiq4eix+WfJ7PGl77vqxQUT4/nURMsFVQJ+Qe9+7pegXbW9/oLZ01/+6AKuZaf7qyMN89p3nGJiOTgACOygY8YEc/Xl3Ue4zxgbu/dR+S3P8dATD2iBhGs6AHR8OPAgMBAAE="
	# The release this installer ships with. A signed pointer naming anything older is a
	# rollback (a bucket writer or a mirror re-serving an old, validly signed release) and
	# is refused; SYRE_VERSION installs an older release on purpose.
	RELEASE_FLOOR="0.5.0"

	say() { printf 'syre-install: %s\n' "$*" >&2; }
	die() {
		say "error: $*"
		exit 1
	}
	have() { command -v "$1" >/dev/null 2>&1; }

	have openssl || die "needs openssl to check the release signature (install it with your package manager and run this again)"
	have tar || die "needs tar to unpack the download"
	have awk || die "needs awk to read the release's SHA256SUMS"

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

	# ---- where the releases are ------------------------------------------------------
	fallback=
	if [ -n "${SYRE_DOWNLOAD_URL:-}" ]; then
		base="${SYRE_DOWNLOAD_URL%/}"
	elif [ -n "${SYRE_SITE:-}" ]; then
		base="${SYRE_SITE%/}/releases"
	else
		base="https://syre.dev/releases"
		fallback="https://syre.web.app/releases"
	fi

	# download URL FILE: 0 when FILE holds the body, 1 on an HTTP error (the status is in
	# $http_status), 2 when the server could not be reached at all.
	set_transport() {
		case "$1" in
		https://?*) proto='=https' ;;
		http://127.0.0.1:* | http://127.0.0.1/* | http://localhost:* | http://localhost/* | http://\[::1\]:* | http://\[::1\]/*) proto='=http' ;;
		file:///*) proto='=file' ;;
		*) die "the release URL must be https:// (http:// only on loopback, or file:///): $1" ;;
		esac
	}
	retries=2
	if have curl; then
		download() {
			http_status=$(curl -fsSL --retry "$retries" --connect-timeout 10 --proto "$proto" --proto-redir "$proto" \
				-o "$2" -w '%{http_code}' "$1" 2>"$tmp/curl.err")
			case $? in
			0) return 0 ;;
			22) return 1 ;; # an HTTP error: the caller says what it means
			esac
			cat "$tmp/curl.err" >&2
			http_status=
			return 2
		}
	elif have wget; then
		download() {
			# wget cannot tell a missing file from an unreachable server.
			http_status=
			wget -q -O "$2" "$1" && return 0
			return 2
		}
	else
		die "needs curl or wget to download Syre"
	fi

	# first PATH FILE: download $base/PATH, moving to the fallback site when the default
	# one can't be reached at all (before syre.dev's DNS is live). Returns download's status.
	first() {
		# With a fallback, one try at the default site: an unreachable one shouldn't cost
		# three connect timeouts.
		[ -z "$fallback" ] || retries=0
		download "$base/$1" "$2"
		rc=$?
		retries=2
		if [ "$rc" -eq 2 ] && [ -n "$fallback" ]; then
			say "$base is unreachable; trying $fallback"
			base="$fallback"
			set_transport "$base"
			download "$base/$1" "$2"
			rc=$?
		fi
		fallback=
		return "$rc"
	}

	tmp=$(mktemp -d "${TMPDIR:-/var/tmp}/syre-install.XXXXXX") || die "cannot create a temp directory in ${TMPDIR:-/var/tmp}"
	trap 'rm -rf "$tmp"' EXIT
	trap 'exit 130' INT TERM

	# ---- signatures --------------------------------------------------------------------
	{
		printf '%s\n' "-----BEGIN PUBLIC KEY-----"
		printf '%s' "$RELEASE_RSA_SPKI" | fold -w 64
		printf '\n%s\n' "-----END PUBLIC KEY-----"
	} >"$tmp/release-public.pem"

	# verify_signature SIGNED SIG WHAT: the release key's signature (base64, one line) in SIG
	# over the exact bytes of SIGNED, or die.
	verify_signature() {
		sig_text=$(tr -d '\r\n' <"$2")
		if [ "${#sig_text}" -ne 512 ] || ! printf '%s' "$sig_text" | LC_ALL=C grep -Eq '^[A-Za-z0-9+/]+={0,2}$'; then
			die "the $3 signature is malformed; refusing the download"
		fi
		printf '%s' "$sig_text" | openssl base64 -d -A >"$2.bin" 2>/dev/null || die "the $3 signature is not valid base64"
		[ "$(wc -c <"$2.bin" | tr -d '[:space:]')" = 384 ] || die "the $3 signature is not an RSA-3072 signature"
		openssl dgst -sha256 -verify "$tmp/release-public.pem" -signature "$2.bin" "$1" >/dev/null 2>&1 ||
			die "the $3 signature does not verify against Syre's release key: the download is corrupt or was tampered with; nothing was installed"
	}

	# ver_ge A B: A >= B as versions; a pre-release (0.6.0-rc1) is below its release.
	ver_ge() {
		a=${1%%-*} b=${2%%-*}
		hi=$(printf '%s\n%s\n' "$a" "$b" | sort -t. -k1,1n -k2,2n -k3,3n | tail -n 1)
		[ "$hi" = "$a" ] || return 1
		[ "$a" != "$b" ] || [ "$1" = "$a" ] || [ "$2" != "$b" ]
	}

	# sums_entry SUMS NAME: the one exact entry's hash, or nothing (and false) when the file
	# is malformed, names NAME twice, or not at all.
	sums_entry() {
		awk -v wanted="$2" '
			{
				hash = substr($0, 1, 64); sep = substr($0, 65, 2); entry = substr($0, 67)
				if (length(hash) != 64 || hash !~ /^[0-9A-Fa-f]+$/ || sep != "  " || entry !~ /^[A-Za-z0-9][A-Za-z0-9._-]*$/ || seen[entry]++) bad = 1
				if (entry == wanted) { matches++; found = tolower(hash) }
			}
			END { if (bad || matches != 1) exit 1; print found }
		' "$1"
	}

	# ---- which release -------------------------------------------------------------------
	version="${SYRE_VERSION:-}"
	version="${version#v}"
	set_transport "$base"
	if [ -z "$version" ]; then
		say "reading the latest release from $base/latest/LATEST"
		first latest/LATEST "$tmp/LATEST"
		rc=$?
		if [ "$rc" -eq 1 ] && { [ "$http_status" = 404 ] || [ "$http_status" = 403 ]; }; then
			die "no Syre release has been published at $base yet (there is no latest/LATEST), so there is nothing to install. Watch https://github.com/BryanSant/syre for the first release, or build from source (make all)."
		fi
		if [ "$rc" -eq 2 ] && ! have curl; then
			die "cannot read $base/latest/LATEST: the site is unreachable, or no Syre release has been published there yet"
		fi
		[ "$rc" -eq 0 ] || die "cannot read $base/latest/LATEST${http_status:+ (HTTP $http_status)}"

		# LATEST is exactly three LF-terminated lines: version, issued, and the signature
		# over the first two.
		[ "$(wc -l <"$tmp/LATEST" | tr -d '[:space:]')" = 3 ] || die "the latest-release pointer at $base is malformed; refusing"
		l1=$(sed -n 1p "$tmp/LATEST")
		l2=$(sed -n 2p "$tmp/LATEST")
		l3=$(sed -n 3p "$tmp/LATEST")
		if ! printf '%s\n' "$l1" | LC_ALL=C grep -Eq '^version [0-9]+\.[0-9]+\.[0-9]+([-.][A-Za-z0-9]+)*$' ||
			! printf '%s\n' "$l2" | LC_ALL=C grep -Eq '^issued [0-9]{1,18}$' ||
			! printf '%s\n' "$l3" | LC_ALL=C grep -Eq '^signature [A-Za-z0-9+/]+={0,2}$'; then
			die "the latest-release pointer at $base is malformed; refusing"
		fi
		# Nothing after the third line's LF.
		[ "$(wc -c <"$tmp/LATEST" | tr -d '[:space:]')" = $((${#l1} + ${#l2} + ${#l3} + 3)) ] ||
			die "the latest-release pointer at $base is malformed; refusing"
		printf '%s\n%s\n' "$l1" "$l2" >"$tmp/LATEST.body"
		printf '%s\n' "${l3#signature }" >"$tmp/LATEST.sig"
		verify_signature "$tmp/LATEST.body" "$tmp/LATEST.sig" "latest-release pointer"
		version=${l1#version }
		ver_ge "$version" "$RELEASE_FLOOR" ||
			die "the latest-release pointer names $version, older than the $RELEASE_FLOOR this installer ships with; refusing a rolled-back pointer (set SYRE_VERSION to install an older release on purpose)"
	fi
	case "$version" in
	"" | *[!A-Za-z0-9._-]*) die "invalid release version: $version" ;;
	esac

	# ---- the release's signed checksums, then the archive ----------------------------------
	first "$version/SHA256SUMS" "$tmp/SHA256SUMS" ||
		die "cannot download $base/$version/SHA256SUMS${http_status:+ (HTTP $http_status)}: is $version a Syre release?"
	rel="$base/$version"
	download "$rel/SHA256SUMS.sig" "$tmp/SHA256SUMS.sig" || die "cannot download $rel/SHA256SUMS.sig"
	verify_signature "$tmp/SHA256SUMS" "$tmp/SHA256SUMS.sig" "release"
	say "verified the signature of Syre $version's SHA256SUMS"

	archive="syre_${version}_${os}_${arch}.tar.gz"
	want=$(sums_entry "$tmp/SHA256SUMS" "$archive") || die "Syre $version's SHA256SUMS has no single exact entry for $archive"
	say "downloading $archive"
	download "$rel/$archive" "$tmp/$archive" || die "cannot download $rel/$archive"
	have_sum=$(openssl dgst -sha256 "$tmp/$archive" | awk '{print tolower($NF)}')
	if [ "$have_sum" != "$want" ]; then
		die "checksum mismatch for $archive: expected $want, got $have_sum. The download is corrupt or was tampered with; nothing was installed"
	fi
	say "verified SHA-256 of $archive"

	if ! { mkdir "$tmp/x" && tar -xzf "$tmp/$archive" -C "$tmp/x"; }; then
		die "cannot unpack $archive"
	fi
	for f in syre syred; do
		[ -f "$tmp/x/$f" ] || die "$archive has no $f"
		chmod 755 "$tmp/x/$f"
	done
	if [ "$os" = darwin ] && have xattr; then
		# Only now that the signature and checksum matched: don't let Gatekeeper block what
		# we verified.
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
