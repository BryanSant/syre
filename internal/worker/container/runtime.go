package container

import (
	"bytes"
	"context"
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

var (
	detectMu   sync.Mutex
	detectAt   time.Time
	detectList []protocol.ContainerRuntime
)

// lookPath and runProbe are variables so tests can stand in for the host.
var (
	lookPath = exec.LookPath
	runProbe = func(ctx context.Context, bin string, args ...string) (string, error) {
		out, err := executil.CommandContext(ctx, bin, args...).Output()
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
	if !detectAt.IsZero() && time.Since(detectAt) < detectTTL {
		return detectList
	}
	detectList = probeRuntimes(ctx)
	detectAt = time.Now()
	return detectList
}

func probeRuntimes(ctx context.Context) []protocol.ContainerRuntime {
	var out []protocol.ContainerRuntime
	if p, err := lookPath("podman"); err == nil {
		c, cancel := context.WithTimeout(ctx, probeTimeout)
		ver, verr := runProbe(c, p, "version", "--format", "{{.Client.Version}}")
		rl, _ := runProbe(c, p, "info", "--format", "{{.Host.Security.Rootless}}")
		cancel()
		if verr == nil {
			out = append(out, protocol.ContainerRuntime{Name: "podman", Path: p, Version: ver, Rootless: rl == "true"})
		}
	}
	if p, err := lookPath("docker"); err == nil && !podmanShim(p) {
		c, cancel := context.WithTimeout(ctx, probeTimeout)
		ver, verr := runProbe(c, p, "version", "--format", "{{.Client.Version}}")
		sec, ierr := runProbe(c, p, "info", "--format", "{{.SecurityOptions}}")
		cancel()
		if verr == nil && ierr == nil {
			out = append(out, protocol.ContainerRuntime{Name: "docker", Path: p, Version: ver, Rootless: strings.Contains(sec, "rootless")})
		}
	}
	sortRuntimes(out)
	return out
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

// Preferred is the runtime hermetic_container uses (the first of rs).
func Preferred(rs []protocol.ContainerRuntime) (protocol.ContainerRuntime, bool) {
	if len(rs) == 0 {
		return protocol.ContainerRuntime{}, false
	}
	return rs[0], true
}
