#!/bin/sh
# Where syred writes the user units it deploys (it would make it too; a runbook may
# prepare more of the user's side, unprivileged).
set -eu
mkdir -p "$HOME/.config/systemd/user"
