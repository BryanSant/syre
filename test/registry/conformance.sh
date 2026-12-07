#!/bin/sh
# The OCI distribution-spec conformance suite against a real hub (docs/design/registry.md,
# "Conformance"): build syre, start it on a loopback port in a throwaway Syre home with
# authentication on, make the project "conformance", build the suite's test binary at a
# pinned release and run its pull, push, content discovery and content management
# workflows, signing in with the hub's recovery key as the Basic password. The hub does
# not mount a blob without ?from= (OCI_AUTOMATIC_CROSSMOUNT=0: it starts an upload).
#
#   sh test/registry/conformance.sh          (make registry-conformance)
#
# Needs go, git and curl. OCI_CONFORMANCE_VERSION picks the suite's tag; the report
# (junit.xml, report.html) lands in $OCI_REPORT_DIR, else the work directory, which is
# kept when KEEP=1.
set -eu

root=$(cd "$(dirname "$0")/../.." && pwd)
version=${OCI_CONFORMANCE_VERSION:-v1.1.1}
port=${OCI_CONFORMANCE_PORT:-18431}
key=conformance-recovery-key-0123456789
work=$(mktemp -d "${TMPDIR:-/var/tmp}/syre-oci-conformance.XXXXXX")
exe=$(go env GOEXE)
hub=
cleanup() {
	if [ -n "$hub" ]; then kill "$hub" 2>/dev/null || true; wait "$hub" 2>/dev/null || true; fi
	if [ "${KEEP:-0}" != 1 ]; then rm -rf "$work"; else echo "kept $work"; fi
}
trap cleanup EXIT INT TERM

echo "building syre"
(cd "$root" && go build -o "$work/syre$exe" ./cmd/syre)

echo "building the conformance suite $version"
git clone -q --depth 1 --branch "$version" https://github.com/opencontainers/distribution-spec "$work/spec" 2>/dev/null
(cd "$work/spec/conformance" && go test -c -o "$work/conformance.test$exe" .)

echo "starting the hub on 127.0.0.1:$port"
mkdir -p "$work/home"
SYRE_HOME="$work/home" SYRED_HOME="$work/home" SYRE_INSTALL_DRY_RUN=1 SYRE_DISABLE_AGENT_DISCOVERY=1 \
	"$work/syre$exe" serve --listen "127.0.0.1:$port" --db "$work/home/syre.db" --recovery-key "$key" \
	--log-file "$work/hub.log" >"$work/hub.out" 2>&1 &
hub=$!
base="http://127.0.0.1:$port"
i=0
until curl -fsS -o /dev/null "$base/api/health"; do
	i=$((i + 1))
	if [ "$i" -gt 150 ]; then echo "the hub did not start:"; cat "$work/hub.out" "$work/hub.log" 2>/dev/null; exit 1; fi
	sleep 0.2
done
curl -fsS -o /dev/null -X POST -H "Authorization: Bearer $key" -H 'Content-Type: application/json' \
	-d '{"name":"conformance"}' "$base/api/projects"

report=${OCI_REPORT_DIR:-$work/report}
mkdir -p "$report"
echo "running the suite (report in $report)"
status=0
(
	cd "$report"
	OCI_ROOT_URL="$base" OCI_NAMESPACE=conformance/repo-a OCI_CROSSMOUNT_NAMESPACE=conformance/repo-b \
		OCI_USERNAME=syre OCI_PASSWORD="$key" \
		OCI_TEST_PULL=1 OCI_TEST_PUSH=1 OCI_TEST_CONTENT_DISCOVERY=1 OCI_TEST_CONTENT_MANAGEMENT=1 \
		OCI_AUTOMATIC_CROSSMOUNT=0 \
		OCI_HIDE_SKIPPED_WORKFLOWS=0 OCI_DEBUG=${OCI_DEBUG:-0} OCI_REPORT_DIR="$report" \
		"$work/conformance.test$exe"
) || status=$?
if [ "$status" -ne 0 ]; then
	echo "the conformance suite failed; the hub's log:"
	tail -n 50 "$work/hub.log" 2>/dev/null || true
fi
exit "$status"
