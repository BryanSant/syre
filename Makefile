.PHONY: all build web mac-launcher mac-tray linux-app build-controller build-worker build-all test test-race test-e2e registry-conformance lint vuln clean dev-controller dev-worker

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
GOLANGCI_LINT_VERSION := v2.15.0

all: web build

web:
	cd web && npm run build
	rm -rf internal/controller/webdist/*
	cp -R web/dist/. internal/controller/webdist/
	touch internal/controller/webdist/.gitkeep

build-controller: linux-app
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/syre ./cmd/syre

build-worker:
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/syred ./cmd/syred

build: build-controller build-worker

build-all: web linux-app
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o dist/syre-linux-amd64 ./cmd/syre
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o dist/syre-linux-arm64 ./cmd/syre
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o dist/syre-darwin-arm64 ./cmd/syre
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o dist/syred-linux-amd64 ./cmd/syred
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o dist/syred-linux-arm64 ./cmd/syred
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o dist/syred-darwin-arm64 ./cmd/syred
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o dist/syred-darwin-amd64 ./cmd/syred
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o dist/syred-windows-amd64.exe ./cmd/syred

# Syre.app's executable (internal/setup/maclauncher): a prebuilt universal binary that
# syre embeds, since syre itself builds without cgo on any host. Rebuild it on a Mac
# after changing launcher.m and commit the result; the source's recorded hash lets a test
# catch a change that was not rebuilt.
mac-launcher:
	clang -fobjc-arc -Os -mmacosx-version-min=11.0 -arch arm64 -arch x86_64 \
		-framework Cocoa -framework WebKit -framework UserNotifications \
		-o internal/setup/maclauncher/syre-launcher internal/setup/maclauncher/launcher.m
	strip -x internal/setup/maclauncher/syre-launcher
	codesign --force --sign - internal/setup/maclauncher/syre-launcher
	shasum -a 256 internal/setup/maclauncher/launcher.m | cut -d' ' -f1 > internal/setup/maclauncher/syre-launcher.source-sha256

# The macOS menu bar icon (internal/tray/mactray): a prebuilt universal helper that syre and
# syred embed, the same way. Rebuild it on a Mac after changing tray.m and commit the result.
mac-tray:
	clang -fobjc-arc -Os -mmacosx-version-min=11.0 -arch arm64 -arch x86_64 \
		-framework Cocoa \
		-o internal/tray/mactray/syre-tray internal/tray/mactray/tray.m
	strip -x internal/tray/mactray/syre-tray
	codesign --force --sign - internal/tray/mactray/syre-tray
	shasum -a 256 internal/tray/mactray/tray.m | cut -d' ' -f1 > internal/tray/mactray/syre-tray.source-sha256

# The Linux desktop app's window (cmd/syre-app), which syre embeds for its own arch
# (cmd/syre/linuxapp). It loads WebKitGTK at run time with purego, so it needs no cgo
# and builds on any host; syre without it has no desktop app on Linux.
linux-app:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o cmd/syre/linuxapp/syre-app-linux-amd64 ./cmd/syre-app
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o cmd/syre/linuxapp/syre-app-linux-arm64 ./cmd/syre-app

test:
	go test ./...

test-race:
	go test -race ./...

lint:
	@test -z "$$(gofmt -l cmd internal)" || (gofmt -l cmd internal; exit 1)
	go mod tidy -diff
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run ./...

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...

# The OCI distribution-spec conformance suite against a real hub's registry (needs git,
# curl and network access to fetch the suite; docs/design/registry.md).
registry-conformance:
	sh test/registry/conformance.sh

test-e2e: all
	cd web && npm run test:e2e

dev-controller:
	go run ./cmd/syre serve --no-auth

dev-worker:
	go run ./cmd/syred run --enable-mock-driver --controller ws://127.0.0.1:8420/ws/worker

clean:
	rm -rf bin dist web/dist internal/controller/webdist/* cmd/syre/linuxapp/syre-app-linux-*
	touch internal/controller/webdist/.gitkeep
