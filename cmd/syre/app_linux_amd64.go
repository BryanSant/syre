package main

import "embed"

// linuxApp holds the prebuilt cmd/syre-app for this architecture (make linux-app),
// when it was built. The pattern matches README.md (always there, so a fresh checkout
// builds) and syre-app-linux-amd64, but not syre-app-linux-arm64: syre carries only
// its own architecture's host. TestLinuxAppEmbedPatterns checks it.
//
//go:embed linuxapp/*[.d][m6]*
var linuxApp embed.FS
