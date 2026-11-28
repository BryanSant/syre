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

# Root only installs a downloader where the image has none (Ubuntu) and adds the user.
# shellcheck disable=SC2016 # expanded in the container
"$engine" exec "$name" sh -euc '
	if ! command -v curl >/dev/null && ! command -v wget >/dev/null; then
		apt-get update -qq && apt-get install -y -qq curl ca-certificates >/dev/null
	fi
	useradd -m syretest 2>/dev/null || adduser -D syretest
	. /etc/os-release && echo "== $PRETTY_NAME, /bin/sh is $(readlink -f /bin/sh)"
'
# shellcheck disable=SC2016 # expanded in the container
"$engine" exec --user syretest --workdir /home/syretest -e HOME=/home/syretest -e BASE="$base" "$name" sh -euc '
	if command -v curl >/dev/null; then curl -fsSL "$BASE/install-sh-test.sh"; else wget -qO- "$BASE/install-sh-test.sh"; fi >/var/tmp/install-sh-test.sh
	sh /var/tmp/install-sh-test.sh "$BASE" --no-service --no-open
'
