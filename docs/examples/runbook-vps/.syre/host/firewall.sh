#!/bin/sh
# ufw: deny what comes in except SSH, HTTP and HTTPS. SSH is allowed before the
# firewall is enabled, so applying this over SSH never locks anyone out.
set -eu
export DEBIAN_FRONTEND=noninteractive
if ! command -v ufw >/dev/null 2>&1; then
	apt-get update -qq
	apt-get install -y -qq --no-install-recommends ufw
fi
ufw default deny incoming
ufw default allow outgoing
ufw allow 22/tcp
ufw allow 80/tcp
ufw allow 443/tcp
ufw --force enable
