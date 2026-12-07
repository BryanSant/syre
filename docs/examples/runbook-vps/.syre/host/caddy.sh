#!/bin/sh
# Caddy from the distribution as the reverse proxy in front of the application (a
# deployed service listening on 127.0.0.1:8080), with automatic HTTPS for SITE.
set -eu
SITE=example.com      # your domain
UPSTREAM=127.0.0.1:8080
export DEBIAN_FRONTEND=noninteractive
if ! command -v caddy >/dev/null 2>&1; then
	apt-get update -qq
	apt-get install -y -qq --no-install-recommends caddy
fi
mkdir -p /etc/caddy
tmp=$(mktemp)
cat > "$tmp" <<CADDY
# syre-managed v1: written by the runbook's caddy step; edit the runbook, not this file.
$SITE {
	encode zstd gzip
	reverse_proxy $UPSTREAM
}
CADDY
caddy validate --adapter caddyfile --config "$tmp" >/dev/null
install -m 0644 "$tmp" /etc/caddy/Caddyfile
rm -f "$tmp"
systemctl enable caddy
systemctl reload-or-restart caddy
