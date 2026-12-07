package guest

import (
	"context"
	"errors"
	"strings"
)

// Disposable guests (docs/design/runbooks.md, "Proofs"): a fresh guest of an operating
// system image, made for one job and destroyed after it. The runbook domain proves a
// runbook on one before it is applied to a real host. Unlike the guests above (machines
// syred is installed into and attached through), a disposable guest is never a machine of
// the fleet: syred only runs commands in it.
//
// A guest is the distribution's official base image (Image.Ref, an OCI reference such as
// docker.io/library/ubuntu:24.04) made to look like a fresh server: systemd as its init
// where the backend can boot it, and an unprivileged user DisposableUser for the steps
// that do not run as root. Backends, by platform:
//
//	Linux    Podman (systemd booted), Docker (no init: systemctl does not work there)
//	macOS    Podman (its machine), Docker (Docker Desktop)
//	Windows  WSL (an imported distribution, systemd booted), then Podman and Docker
//
// Apple's container, Lima and OrbStack could host them too and are not implemented.

// DisposableUser is the unprivileged user every disposable guest has.
const DisposableUser = "syre"

// ErrNoBackend: no backend on this machine can make a disposable guest.
var ErrNoBackend = errors.New("no backend for a disposable guest on this machine (Podman or Docker; WSL on Windows)")

// Image is the OS a disposable guest runs.
type Image struct {
	// Ref is an OCI reference of the distribution's base image.
	Ref string
	// Arch is its GOARCH ("" this machine's); a guest runs natively, never emulated.
	Arch string
}

// ExecRequest is one command in a guest.
type ExecRequest struct {
	Argv []string
	// User runs it ("root" or DisposableUser; "" root).
	User string
	// Dir is the working directory ("" the user's home).
	Dir string
	// Env are extra KEY=VALUE entries.
	Env   []string
	Stdin []byte
}

// ExecResult is how a command in a guest ended. Exit is -1 when it could not be run (Err)
// or ctx ended first.
type ExecResult struct {
	Exit   int
	Output []byte
	Err    error
}

// Disposable is one disposable guest.
type Disposable interface {
	// Backend is the runtime that runs it.
	Backend() Kind
	// Exec runs a command in it and returns once it ended or ctx is done (then the
	// command is killed from the host's side).
	Exec(ctx context.Context, r ExecRequest) ExecResult
	// Destroy removes the guest and everything in it. It is safe to call twice.
	Destroy(ctx context.Context) error
}

// Provisioner makes disposable guests with one backend.
type Provisioner interface {
	Kind() Kind
	// Available is a cheap check that the backend is installed.
	Available(ctx context.Context) bool
	// Create makes a fresh guest of img, ready for Exec.
	Create(ctx context.Context, img Image) (Disposable, error)
}

// ProvisionerConfig is what provisioners need of the host.
type ProvisionerConfig struct {
	// CacheDir keeps what makes the next guest cheaper (WSL's prepared root
	// filesystems). "" disables caching.
	CacheDir string
}

// Provisioners returns this platform's provisioners, preferred first.
func Provisioners(cfg ProvisionerConfig) []Provisioner {
	return platformProvisioners(cfg)
}

// NewDisposable makes a guest of img with the first available provisioner of ps.
func NewDisposable(ctx context.Context, ps []Provisioner, img Image) (Disposable, error) {
	for _, p := range ps {
		if p.Available(ctx) {
			return p.Create(ctx, img)
		}
	}
	return nil, ErrNoBackend
}

// ProofBackends lists the kinds of ps that are available: what a machine advertises it can
// prove runbooks with.
func ProofBackends(ctx context.Context, ps []Provisioner) []string {
	var out []string
	for _, p := range ps {
		if p.Available(ctx) {
			out = append(out, string(p.Kind()))
		}
	}
	return out
}

// ImageFor is the base image of a Linux distribution by its os-release ID and VERSION_ID:
// the distribution's official image on Docker Hub ("" when either is unknown).
func ImageFor(distro, version string) string {
	distro, version = strings.ToLower(strings.TrimSpace(distro)), strings.TrimSpace(version)
	if distro == "" || version == "" || strings.ContainsAny(distro+version, "/:@ ") {
		return ""
	}
	return "docker.io/library/" + distro + ":" + version
}

// setupScript makes a base image look like a fresh server: systemd as its init (the
// official base images have none; a server boots with it) and the unprivileged user. It
// runs as root once per guest (Podman: once per prepared image; WSL: once per cached root
// filesystem). The package lists are removed again, as on a fresh image.
const setupScript = `set -e
if command -v apt-get >/dev/null 2>&1; then
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -qq
  apt-get install -y -qq --no-install-recommends systemd systemd-sysv dbus dbus-user-session libpam-systemd >/dev/null
  rm -rf /var/lib/apt/lists/*
elif command -v dnf >/dev/null 2>&1; then
  dnf -y -q install systemd passwd shadow-utils >/dev/null
  dnf clean all >/dev/null
fi
id ` + DisposableUser + ` >/dev/null 2>&1 || useradd -m -s /bin/sh ` + DisposableUser + `
`
