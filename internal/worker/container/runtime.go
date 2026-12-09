package container

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
)

// probeTimeout bounds one runtime probe (`podman info` can be slow on a cold store).
const probeTimeout = 15 * time.Second

// detectTTL is how long a detection is reused: runtimes are installed rarely, and facts
// are collected often.
const detectTTL = 10 * time.Minute

// detectRetryTTL is how long a detection in which an installed runtime's probe failed
// (a slow `podman info` on a busy machine) is reused before probing again.
const detectRetryTTL = 30 * time.Second

var (
	detectMu   sync.Mutex
	detectAt   time.Time
	detectFor  time.Duration // how long detectList is reused
	detectList []protocol.ContainerRuntime
)

// lookPath and runProbe are variables so tests can stand in for the host.
var (
	lookPath = exec.LookPath
	runProbe = func(ctx context.Context, bin string, args ...string) (string, error) {
		out, err := executil.Probe(ctx, probeTimeout, bin, args...)
		return strings.TrimSpace(string(out)), err
	}
	goos = runtime.GOOS
	// podmanShim reports a `docker` that is Podman's compatibility script
	// (podman-docker): it is Podman, already listed.
	podmanShim = func(path string) bool {
		f, err := os.Open(path)
		if err != nil {
			return false
		}
		defer f.Close()
		buf := make([]byte, 4096)
		n, _ := io.ReadFull(f, buf)
		head := buf[:n]
		return bytes.HasPrefix(head, []byte("#!")) && bytes.Contains(head, []byte("podman"))
	}
)

// Detect lists the container runtimes on this host, preferred first: rootless Podman,
// Podman, rootless Docker, Docker. Linux only (elsewhere it is empty: hermetic_container
// is not offered). A `docker` that is Podman's compatibility shim counts as Podman.
func Detect(ctx context.Context) []protocol.ContainerRuntime {
	if goos != "linux" {
		return nil
	}
	detectMu.Lock()
	defer detectMu.Unlock()
	if !detectAt.IsZero() && time.Since(detectAt) < detectFor {
		return detectList
	}
	list, complete := probeRuntimes(ctx)
	if ctx.Err() != nil {
		return list // the caller gave up: the probes say nothing about the host
	}
	detectList, detectAt, detectFor = list, time.Now(), detectTTL
	if !complete {
		detectFor = detectRetryTTL
	}
	return detectList
}

// probeRuntimes lists the runtimes that answered; complete is false when a runtime on
// PATH did not answer its probes.
func probeRuntimes(ctx context.Context) (out []protocol.ContainerRuntime, complete bool) {
	complete = true
	if p, err := lookPath("podman"); err == nil {
		c, cancel := context.WithTimeout(ctx, probeTimeout)
		ver, verr := runProbe(c, p, "version", "--format", "{{.Client.Version}}")
		rl, _ := runProbe(c, p, "info", "--format", "{{.Host.Security.Rootless}}")
		cancel()
		if verr == nil {
			out = append(out, protocol.ContainerRuntime{Name: "podman", Path: p, Version: ver, Rootless: rl == "true"})
		} else {
			complete = false
		}
	}
	if p, err := lookPath("docker"); err == nil && !podmanShim(p) {
		c, cancel := context.WithTimeout(ctx, probeTimeout)
		ver, verr := runProbe(c, p, "version", "--format", "{{.Client.Version}}")
		sec, ierr := runProbe(c, p, "info", "--format", "{{.SecurityOptions}}")
		cancel()
		if verr == nil && ierr == nil {
			out = append(out, protocol.ContainerRuntime{Name: "docker", Path: p, Version: ver, Rootless: strings.Contains(sec, "rootless")})
		} else {
			complete = false
		}
	}
	sortRuntimes(out)
	return out, complete
}

// rank orders runtimes: rootless Podman, Podman, rootless Docker, Docker.
func rank(r protocol.ContainerRuntime) int {
	n := 0
	if r.Name != "podman" {
		n += 2
	}
	if !r.Rootless {
		n++
	}
	return n
}

func sortRuntimes(rs []protocol.ContainerRuntime) {
	for i := 1; i < len(rs); i++ {
		for j := i; j > 0 && rank(rs[j]) < rank(rs[j-1]); j-- {
			rs[j], rs[j-1] = rs[j-1], rs[j]
		}
	}
}

// ComposeCommand is the compose command that runs a compose project with runtime rt, as
// an argv prefix (docs/design/factory.md, "Compose services"):
//
//   - Podman: podman-compose when it is on PATH (it drives podman directly, no socket),
//     else `podman compose` when Podman finds a compose provider for it;
//   - Docker: `docker compose` (the plugin), else docker-compose.
//
// A compose command of the other runtime would start the project with images the
// runtime that loaded them does not have, so none is taken.
func ComposeCommand(ctx context.Context, rt protocol.ContainerRuntime) ([]string, error) {
	c, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	switch rt.Name {
	case "podman":
		if p, err := lookPath("podman-compose"); err == nil {
			return []string{p}, nil
		}
		if _, err := runProbe(c, rt.Path, "compose", "version"); err == nil {
			return []string{rt.Path, "compose"}, nil
		}
		return nil, errors.New("podman has no compose command here: install podman-compose (or docker-compose, which `podman compose` uses with the podman socket)")
	case "docker":
		if _, err := runProbe(c, rt.Path, "compose", "version"); err == nil {
			return []string{rt.Path, "compose"}, nil
		}
		if p, err := lookPath("docker-compose"); err == nil {
			return []string{p}, nil
		}
		return nil, errors.New("docker has no compose command here: install the Docker Compose plugin")
	}
	return nil, fmt.Errorf("unknown container runtime %q", rt.Name)
}

// Preferred is the runtime hermetic_container uses (the first of rs).
func Preferred(rs []protocol.ContainerRuntime) (protocol.ContainerRuntime, bool) {
	if len(rs) == 0 {
		return protocol.ContainerRuntime{}, false
	}
	return rs[0], true
}
