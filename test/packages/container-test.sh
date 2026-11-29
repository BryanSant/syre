#!/bin/sh
# Installs the snapshot's native package (.deb, .rpm or Arch) in a clean container of
# IMAGE, checks that `syre setup` run by an ordinary user recognizes it (copies no
# binaries, makes no second launcher, and replaces what an earlier archive install
# made), then removes the package and checks that nothing of it is left.
#
#   container-test.sh IMAGE DIST
#
# DIST is goreleaser's dist/ from `goreleaser release --snapshot`. CONTAINER_ENGINE
# picks podman or docker.
set -eu
image=${1:?usage: container-test.sh IMAGE DIST}
dist=${2:?usage: container-test.sh IMAGE DIST}
engine=${CONTAINER_ENGINE:-$(command -v podman >/dev/null 2>&1 && echo podman || echo docker)}

case $(uname -m) in
x86_64 | amd64) goarch=amd64 rpmarch=x86_64 ;;
aarch64 | arm64) goarch=arm64 rpmarch=aarch64 ;;
*)
	echo "unsupported architecture $(uname -m)" >&2
	exit 1
	;;
esac
pick() {
	# shellcheck disable=SC2086 # the pattern is a glob
	set -- $1
	[ -f "$1" ] || {
		echo "no $1 in $dist" >&2
		exit 1
	}
	echo "$1"
}
deb=$(pick "$dist/syre_*_$goarch.deb")
rpm=$(pick "$dist/syre-*.$rpmarch.rpm")
arch=$(pick "$dist/syre-*-$rpmarch.pkg.tar.zst")
archive=$(pick "$dist/syre_*_linux_$goarch.tar.gz")

name="syre-package-test-$$"
"$engine" run -d --rm --name "$name" "$image" sleep 3600 >/dev/null
trap '"$engine" rm -f "$name" >/dev/null 2>&1 || true' EXIT
"$engine" exec "$name" mkdir -p /pkg
for f in "$deb" "$rpm" "$arch" "$archive"; do
	"$engine" cp "$f" "$name:/pkg/"
done

as_root() { "$engine" exec "$name" sh -euc "$1"; }
as_user() { "$engine" exec --user syretest --workdir /home/syretest -e HOME=/home/syretest "$name" sh -euc "$1"; }
step() { printf '\n== %s\n' "$*"; }

# shellcheck disable=SC2016 # expanded in the container
as_root '
	. /etc/os-release && echo "== $PRETTY_NAME"
	useradd -m syretest
'

step "an earlier install from the release archive (what install.sh does)"
# shellcheck disable=SC2016 # expanded in the container
as_user '
	mkdir -p /var/tmp/archive && tar -xzf /pkg/syre_*_linux_*.tar.gz -C /var/tmp/archive
	/var/tmp/archive/syre setup --no-service --no-open >/dev/null
	test -x ~/.local/bin/syre && test -f ~/.local/share/applications/syre.desktop
	echo "ok: ~/.local/bin/syre and ~/.local/share/applications/syre.desktop exist"
'

step "install the package"
# shellcheck disable=SC2016 # expanded in the container
as_root '
	if command -v apt-get >/dev/null; then
		echo manager=dpkg >/pkg/manager
		apt-get install -y -qq /pkg/syre_*.deb >/dev/null
		dpkg -L syre
	elif command -v zypper >/dev/null; then
		echo manager=rpm >/pkg/manager
		zypper --non-interactive install --allow-unsigned-rpm /pkg/syre-*.rpm >/dev/null
		rpm -ql syre
	elif command -v dnf >/dev/null; then
		echo manager=rpm >/pkg/manager
		dnf install -y -q /pkg/syre-*.rpm desktop-file-utils >/dev/null
		rpm -ql syre
	elif command -v pacman >/dev/null; then
		echo manager=pacman >/pkg/manager
		pacman -U --noconfirm /pkg/syre-*.pkg.tar.zst >/dev/null
		pacman -Qql syre
	else
		echo "no package manager I know" >&2
		exit 1
	fi
	test -x /usr/bin/syre && test -x /usr/bin/syred && test -f /usr/share/applications/syre.desktop
	test -f /usr/share/icons/hicolor/scalable/apps/syre.svg && test -f /usr/share/icons/hicolor/512x512/apps/syre.png
	if command -v desktop-file-validate >/dev/null; then
		desktop-file-validate /usr/share/applications/syre.desktop && echo "ok: desktop-file-validate"
	fi
	if ls /usr/lib/systemd/system/syre* /etc/systemd/system/syre* >/dev/null 2>&1; then
		echo "the package installed a system service" >&2
		exit 1
	fi
	/usr/bin/syre --version
'

step "syre setup as the user"
# shellcheck disable=SC2016 # expanded in the container
as_user '
	. /pkg/manager
	out=$(syre setup --no-service --no-open)
	echo "$out"
	echo "$out" | grep -q "use      binaries  package  $manager: /usr/bin/syre, /usr/bin/syred (not copied); launcher /usr/share/applications/syre.desktop"
	echo "$out" | grep -q "binaries  file     $HOME/.local/bin/syre (remove: an earlier copy"
	echo "$out" | grep -q "launcher  file     $HOME/.local/share/applications/syre.desktop (remove: the package"
	for f in ~/.local/bin/syre ~/.local/bin/syred ~/.local/share/applications/syre.desktop ~/.local/share/icons/hicolor/512x512/apps/syre.png; do
		if [ -e "$f" ]; then
			echo "setup left $f" >&2
			exit 1
		fi
	done
	echo "ok: no copied binaries, no per-user launcher"

	out=$(syre setup --no-service --no-open)
	echo "$out" | grep -q "Everything is already set up." || { echo "$out"; exit 1; }
	echo "ok: second run is a no-op"

	echo; syre setup --status --no-service
	syre setup --status | grep -q "binaries  ok       package  $manager: /usr/bin/syre"
	echo; syre setup --dry-run --no-service --no-open | head -n 4

	out=$(syre uninstall)
	echo "$out" | grep -q "$manager installed syre and syred, so they stay; remove them with:" || { echo "$out"; exit 1; }
	test -x /usr/bin/syre
	echo "ok: uninstall keeps the package files"
'

step "remove the package"
# shellcheck disable=SC2016 # expanded in the container
as_root '
	. /pkg/manager
	case $manager in
	dpkg) apt-get purge -y -qq syre >/dev/null; ! dpkg -s syre >/dev/null 2>&1 ;;
	rpm) if command -v zypper >/dev/null; then zypper --non-interactive remove syre >/dev/null; else dnf remove -y -q syre >/dev/null; fi; ! rpm -q syre >/dev/null ;;
	pacman) pacman -R --noconfirm syre >/dev/null; ! pacman -Q syre >/dev/null 2>&1 ;;
	esac
	left=$(ls -d /usr/bin/syre /usr/bin/syred /usr/share/applications/syre.desktop /usr/share/icons/hicolor/*/apps/syre.* /usr/share/doc/syre /usr/share/licenses/syre 2>/dev/null || true)
	if [ -n "$left" ]; then
		echo "removal left: $left" >&2
		exit 1
	fi
	echo "ok: nothing left"
'
printf '\nPASS %s\n' "$image"
