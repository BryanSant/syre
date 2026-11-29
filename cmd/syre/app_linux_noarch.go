//go:build linux && !amd64 && !arm64

package main

import "embed"

// linuxApp is empty: make linux-app builds the host for amd64 and arm64 only.
var linuxApp embed.FS
