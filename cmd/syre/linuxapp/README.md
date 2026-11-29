# Linux desktop app host

`make linux-app` builds `cmd/syre-app` (the WebKitGTK window of `syre app`, SYR-MAZXQ)
into this directory as `syre-app-linux-amd64` and `syre-app-linux-arm64`. syre embeds
the one for its own architecture (`cmd/syre/app_linux_*.go`), and `syre app` writes it
to `<home>/app/syre-app` and runs it.

The binaries are build output and are not committed (see `.gitignore`). This file keeps
the embed patterns matching in a fresh checkout: a syre built without the binaries has
no desktop app on Linux, and `syre app` opens a browser's app window instead.
