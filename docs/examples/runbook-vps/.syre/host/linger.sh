#!/bin/sh
# syred deploys services as its user's systemd units; lingering keeps them running
# without a login and starts them at boot.
set -eu
: "${SYRE_RUNBOOK_USER:?the user the runbook is applied for}"
loginctl enable-linger "$SYRE_RUNBOOK_USER"
