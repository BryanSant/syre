#!/bin/sh
# PostgreSQL from the distribution, listening on localhost only (its default), with a
# database and a role for the application. The role has no password: the application
# connects over the local socket as its own user (peer authentication), or a person sets
# one; a runbook never carries secrets (secret sets are the hub's, at deploy time).
set -eu
DB=app
export DEBIAN_FRONTEND=noninteractive
if ! dpkg -s postgresql >/dev/null 2>&1; then
	apt-get update -qq
	apt-get install -y -qq --no-install-recommends postgresql
fi
systemctl enable --now postgresql
for i in $(seq 1 30); do
	runuser -u postgres -- psql -tAc 'SELECT 1' >/dev/null 2>&1 && break
	sleep 1
done
role="${SYRE_RUNBOOK_USER:-$DB}"
runuser -u postgres -- psql -v ON_ERROR_STOP=1 -tAc "SELECT 1 FROM pg_roles WHERE rolname = '$role'" | grep -q 1 ||
	runuser -u postgres -- createuser "$role"
runuser -u postgres -- psql -v ON_ERROR_STOP=1 -tAc "SELECT 1 FROM pg_database WHERE datname = '$DB'" | grep -q 1 ||
	runuser -u postgres -- createdb -O "$role" "$DB"
