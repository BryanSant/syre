#!/bin/sh
# Runs install-sh-test.sh in a clean container of IMAGE, as an ordinary user.
#
#   container-test.sh IMAGE BASE_URL
#
# BASE_URL must be reachable from the container on the host network (the HTTP server
# serving make_releases.py's OUT). CONTAINER_ENGINE picks podman or docker.
set -eu
image=${1:?usage: container-test.sh IMAGE BASE_URL}
base=${2:?usage: container-test.sh IMAGE BASE_URL}
engine=${CONTAINER_ENGINE:-$(command -v podman >/dev/null 2>&1 && echo podman || echo docker)}

name="syre-install-test-$$"
"$engine" run -d --rm --name "$name" --network host "$image" sleep 3600 >/dev/null
trap '"$engine" rm -f "$name" >/dev/null 2>&1 || true' EXIT

# Root only installs a downloader where the image has none (Ubuntu) and openssl, which the
# installer checks the release signature with, where it is missing; then adds the user.
# shellcheck disable=SC2016 # expanded in the container
"$engine" exec "$name" sh -euc '
	need=
	command -v curl >/dev/null || command -v wget >/dev/null || need="curl ca-certificates"
	command -v openssl >/dev/null || need="$need openssl"
	if [ -n "$need" ]; then
		if command -v apt-get >/dev/null; then apt-get update -qq && apt-get install -y -qq $need >/dev/null
		elif command -v apk >/dev/null; then apk add -q $need
		elif command -v dnf >/dev/null; then dnf install -y -q $need >/dev/null
		elif command -v pacman >/dev/null; then pacman -Sy --noconfirm $need >/dev/null
		fi
	fi
	useradd -m syretest 2>/dev/null || adduser -D syretest
	. /etc/os-release && echo "== $PRETTY_NAME, /bin/sh is $(readlink -f /bin/sh)"
'
# shellcheck disable=SC2016 # expanded in the container
"$engine" exec --user syretest --workdir /home/syretest -e HOME=/home/syretest -e BASE="$base" "$name" sh -euc '
	if command -v curl >/dev/null; then curl -fsSL "$BASE/install-sh-test.sh"; else wget -qO- "$BASE/install-sh-test.sh"; fi >/var/tmp/install-sh-test.sh
	sh /var/tmp/install-sh-test.sh "$BASE" --no-service --no-open
'
