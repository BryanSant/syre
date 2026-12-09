//go:build windows

package guest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/oci"
)

// wslProvisioner makes disposable guests as WSL distributions. The base image's one
// layer (an official distribution image is one root filesystem) is pulled with Syre's
// OCI client, imported once, set up (setupScript; systemd booted through
// /etc/wsl.conf) and exported as a prepared root filesystem in the cache; every guest
// is an import of that, unregistered when destroyed.
//
// Cache layout (<cache> is ProvisionerConfig.CacheDir):
//
//	<cache>/images/                 OCI image layout of the pulled bases
//	<cache>/rootfs/<hex>.tar.gz     a base's layer, as wsl --import reads it
//	<cache>/prepared-<key>.tar      a prepared base (preparedKey)
//	<cache>/guests/<name>/          a guest's virtual disk while it exists
type wslProvisioner struct {
	driver *WSLDriver
	cache  string
	mu     sync.Mutex // one prepare at a time
	// one holds the single WSL guest that may exist at a time: every WSL 2 distribution
	// shares one network namespace, so two guests would undo each other's network.
	one chan struct{}
}

func newWSLProvisioner(cacheDir string) *wslProvisioner {
	return &wslProvisioner{driver: &WSLDriver{}, cache: cacheDir, one: make(chan struct{}, 1)}
}

// WSL 2 distributions share one kernel network namespace: a runbook that enables a
// firewall or changes a network sysctl in a guest would change it for every distribution
// on the machine, and it would outlive the guest. So a WSL guest records the netfilter
// ruleset and the network sysctls when it is made and puts them back before it is
// unregistered, with a private nft (wslNetTools, installed once in the prepared root
// filesystem and the nftables package removed again, so the guest still looks fresh).
// Ports its services open are on the shared network while the proof runs.
const wslNFT = "/opt/syre-proof/nft"

const wslNetTools = `set -e
if ! command -v apt-get >/dev/null 2>&1; then
  echo "WSL guests need a Debian-family image (to keep the shared WSL network unchanged)" >&2
  exit 3
fi
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq --no-install-recommends nftables >/dev/null
mkdir -p /opt/syre-proof
cp /usr/sbin/nft ` + wslNFT + `
apt-mark manual -qq libnftables1 >/dev/null 2>&1 || true
apt-get purge -y -qq nftables >/dev/null
rm -rf /var/lib/apt/lists/*
` + wslNFT + ` --version >/dev/null
`

// wslSysctlRead prints the writable network sysctls, one "path value" per line.
const wslSysctlRead = `for f in /proc/sys/net/ipv4/* /proc/sys/net/ipv4/conf/all/* /proc/sys/net/ipv4/conf/default/* /proc/sys/net/ipv6/conf/all/* /proc/sys/net/ipv6/conf/default/* /proc/sys/net/core/*; do
  [ -f "$f" ] && [ -w "$f" ] || continue
  v=$(cat "$f" 2>/dev/null | tr '\t\n' '  ') || continue
  printf '%s %s\n' "$f" "$v"
done`

// wslSysctlWrite writes back what wslSysctlRead printed (stdin); values a kernel refuses
// are left.
const wslSysctlWrite = `while read -r f v; do printf '%s\n' "$v" > "$f" 2>/dev/null || true; done`

func (p *wslProvisioner) Kind() Kind { return KindWSL }

func (p *wslProvisioner) Available(context.Context) bool {
	if strings.TrimSpace(p.cache) == "" {
		return false
	}
	_, err := p.driver.wslPath()
	return err == nil
}

// wsl runs wsl.exe with args.
func (p *wslProvisioner) wsl(ctx context.Context, args []string, stdin []byte) ExecResult {
	bin, err := p.driver.wslPath()
	if err != nil {
		return ExecResult{Exit: -1, Err: err}
	}
	return runCmd(ctx, bin, args, withWSLUTF8(os.Environ()), stdin)
}

func (p *wslProvisioner) Create(ctx context.Context, img Image) (Disposable, error) {
	if strings.TrimSpace(img.Ref) == "" {
		return nil, errors.New("a disposable guest needs a base image")
	}
	if !p.Available(ctx) {
		return nil, ErrNoBackend
	}
	arch := img.Arch
	if arch == "" {
		arch = runtime.GOARCH
	}
	prepared, err := p.prepared(ctx, img.Ref, arch)
	if err != nil {
		return nil, err
	}
	select {
	case p.one <- struct{}{}:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	name := randomName()
	g, err := p.importGuest(ctx, name, prepared)
	if err != nil {
		<-p.one
		return nil, err
	}
	g.release = func() { <-p.one }
	if err := g.start(); err != nil {
		return nil, p.abandon(ctx, g, err)
	}
	// The shared network as it is before anything runs in the guest (nothing has yet:
	// systemd boots units that do not touch netfilter in a fresh image).
	if err := g.snapshotNet(ctx); err != nil {
		return nil, p.abandon(ctx, g, err)
	}
	if err := waitSystemd(ctx, g); err != nil {
		return nil, p.abandon(ctx, g, err)
	}
	return g, nil
}

// snapshotNet records the shared network's netfilter ruleset and sysctls (kept on the
// host's side, so nothing in the guest can change them).
func (g *wslGuest) snapshotNet(ctx context.Context) error {
	r := g.Exec(ctx, ExecRequest{Argv: []string{wslNFT, "list", "ruleset"}})
	if r.Err != nil || r.Exit != 0 {
		return failure("record the WSL network's firewall rules", r)
	}
	rules := string(r.Output)
	r = g.Exec(ctx, ExecRequest{Argv: []string{"/bin/sh", "-c", wslSysctlRead}})
	if r.Err != nil || r.Exit != 0 {
		return failure("record the WSL network's sysctls", r)
	}
	g.mu.Lock()
	g.ruleset, g.sysctls, g.snapshotted = rules, string(r.Output), true
	g.mu.Unlock()
	return nil
}

// restoreNet puts the shared network back as snapshotNet found it.
func (g *wslGuest) restoreNet(ctx context.Context) error {
	if !g.snapshotted {
		return nil
	}
	r := g.Exec(ctx, ExecRequest{Argv: []string{wslNFT, "-f", "-"}, Stdin: []byte("flush ruleset\n" + g.ruleset)})
	if r.Err != nil || r.Exit != 0 {
		return failure("put the WSL network's firewall rules back (they are shared by every WSL distribution)", r)
	}
	if r := g.Exec(ctx, ExecRequest{Argv: []string{"/bin/sh", "-c", wslSysctlWrite}, Stdin: []byte(g.sysctls)}); r.Err != nil {
		return failure("put the WSL network's sysctls back", r)
	}
	return nil
}

// abandon destroys a guest that could not be made ready.
func (p *wslProvisioner) abandon(ctx context.Context, g *wslGuest, err error) error {
	cctx, cancel := cleanupContext(ctx)
	defer cancel()
	if derr := g.Destroy(cctx); derr != nil {
		return fmt.Errorf("%w (and removing it: %w)", err, derr)
	}
	return err
}

// importGuest imports tar as the distribution name.
func (p *wslProvisioner) importGuest(ctx context.Context, name, tar string) (*wslGuest, error) {
	dir := filepath.Join(p.cache, "guests", name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if r := p.wsl(ctx, []string{"--import", name, dir, tar, "--version", "2"}, nil); r.Err != nil || r.Exit != 0 {
		_ = os.RemoveAll(dir) // nothing was imported into it
		return nil, failure("wsl --import "+name, r)
	}
	return &wslGuest{p: p, name: name, dir: dir}, nil
}

// prepared returns the prepared root filesystem of ref for arch, making it once.
func (p *wslProvisioner) prepared(ctx context.Context, ref, arch string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	sum := sha256.Sum256([]byte(wslNetTools))
	out := filepath.Join(p.cache, "prepared-"+preparedKey(ref, arch)+"-"+hex.EncodeToString(sum[:4])+".tar")
	if st, err := os.Stat(out); err == nil && st.Size() > 0 {
		return out, nil
	}
	base, err := p.baseRootfs(ctx, ref, arch)
	if err != nil {
		return "", err
	}
	g, err := p.importGuest(ctx, randomName(), base)
	if err != nil {
		return "", err
	}
	cctx, cancel := cleanupContext(ctx)
	defer cancel()
	defer func() {
		_ = g.Destroy(cctx) // the preparing distribution; what matters is the export, or the error already returned
	}()
	root := func(what string, argv ...string) error {
		r := g.Exec(ctx, ExecRequest{Argv: argv})
		if r.Err != nil || r.Exit != 0 {
			return failure("prepare a guest of "+ref+": "+what, r)
		}
		return nil
	}
	if err := root("set it up", "/bin/sh", "-c", setupScript); err != nil {
		return "", err
	}
	if err := root("install the guest's private nft", "/bin/sh", "-c", wslNetTools); err != nil {
		return "", err
	}
	if err := root("boot it with systemd", "/bin/sh", "-c", `printf '[boot]\nsystemd=true\n[user]\ndefault=root\n' > /etc/wsl.conf`); err != nil {
		return "", err
	}
	if r := p.wsl(ctx, []string{"--terminate", g.name}, nil); r.Err != nil || r.Exit != 0 {
		return "", failure("wsl --terminate "+g.name, r)
	}
	tmp := out + ".tmp"
	if r := p.wsl(ctx, []string{"--export", g.name, tmp}, nil); r.Err != nil || r.Exit != 0 {
		_ = os.Remove(tmp) // a partial export is useless
		return "", failure("wsl --export "+g.name, r)
	}
	if err := atomicfile.Replace(tmp, out); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return out, nil
}

// baseRootfs pulls ref's image for linux/arch and returns its one layer as a .tar.gz.
func (p *wslProvisioner) baseRootfs(ctx context.Context, ref, arch string) (string, error) {
	r, err := oci.ParseReference(ref)
	if err != nil {
		return "", err
	}
	if r.Registry == "docker.io" {
		// Docker Hub's name in references; its registry API is served from this host
		// (what docker and podman pull from too).
		r.Registry = "registry-1.docker.io"
	}
	l, err := oci.CreateLayout(filepath.Join(p.cache, "images"))
	if err != nil {
		return "", err
	}
	c := &oci.Client{}
	desc, err := c.Pull(ctx, r, l, oci.PullOptions{Platform: &oci.Platform{OS: "linux", Architecture: arch}})
	if err != nil {
		return "", fmt.Errorf("pull %s (linux/%s): %w", ref, arch, err)
	}
	if kind, ok := oci.KindOf(desc.MediaType); !ok || kind != oci.KindImage {
		return "", fmt.Errorf("%s has no linux/%s image", ref, arch)
	}
	rc, err := l.Open(ctx, desc)
	if err != nil {
		return "", err
	}
	body, err := io.ReadAll(io.LimitReader(rc, oci.MaxManifestSize))
	if cerr := rc.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	var m oci.Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return "", fmt.Errorf("%s: %w", ref, err)
	}
	if len(m.Layers) != 1 {
		return "", fmt.Errorf("%s has %d layers; WSL guests need a one-layer base image (a distribution's official image)", ref, len(m.Layers))
	}
	layer := m.Layers[0]
	if !strings.Contains(layer.MediaType, "gzip") && !strings.HasSuffix(layer.MediaType, ".tar") {
		return "", fmt.Errorf("%s: its layer is %s; WSL imports a tar or a gzip tar", ref, layer.MediaType)
	}
	ext := ".tar"
	if strings.Contains(layer.MediaType, "gzip") {
		ext = ".tar.gz"
	}
	dst := filepath.Join(p.cache, "rootfs", layer.Digest.Hex()+ext)
	if st, err := os.Stat(dst); err == nil && st.Size() == layer.Size {
		return dst, nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", err
	}
	if err := os.Link(l.BlobPath(layer.Digest), dst); err != nil {
		if err := copyFile(l.BlobPath(layer.Digest), dst); err != nil {
			return "", err
		}
	}
	return dst, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() {
		_ = in.Close() // read only
	}()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()    // the copy failed already
		_ = os.Remove(dst) // a partial copy is useless
		return err
	}
	return out.Close()
}

// wslGuest is one disposable WSL distribution. A keepalive session holds it running
// while it exists (WSL stops an idle distribution, and its services with it).
type wslGuest struct {
	p    *wslProvisioner
	name string
	dir  string

	mu        sync.Mutex
	keepalive *exec.Cmd
	destroyed bool
	// release frees the provisioner for the next guest (nil for a preparing one).
	release func()
	// ruleset and sysctls are the shared network before the guest ran anything.
	ruleset, sysctls string
	snapshotted      bool
}

func (g *wslGuest) Backend() Kind { return KindWSL }

// start boots the distribution and holds it running.
func (g *wslGuest) start() error {
	bin, err := g.p.driver.wslPath()
	if err != nil {
		return err
	}
	cmd := executil.Command(bin, "-d", g.name, "-u", "root", "--exec", "sleep", "infinity")
	cmd.Env = withWSLUTF8(os.Environ())
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("boot %s: %w", g.name, err)
	}
	g.mu.Lock()
	g.keepalive = cmd
	g.mu.Unlock()
	return nil
}

func (g *wslGuest) Exec(ctx context.Context, r ExecRequest) ExecResult {
	if len(r.Argv) == 0 {
		return ExecResult{Exit: -1, Err: errors.New("no command")}
	}
	user := r.User
	if user == "" {
		user = "root"
	}
	args := []string{"-d", g.name, "-u", user}
	if r.Dir != "" {
		args = append(args, "--cd", r.Dir)
	}
	// --exec runs argv as it is: after "--", wsl.exe joins it into a line for the
	// user's shell, which would expand it again.
	args = append(args, "--exec")
	if len(r.Env) > 0 {
		args = append(append(args, "env"), r.Env...)
	}
	return g.p.wsl(ctx, append(args, r.Argv...), r.Stdin)
}

func (g *wslGuest) Destroy(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.destroyed {
		return nil
	}
	// The network first, while the distribution runs; a failure is reported, and the
	// guest is removed all the same.
	g.mu.Unlock()
	netErr := g.restoreNet(ctx)
	g.mu.Lock()
	if netErr == nil {
		g.snapshotted = false
	}
	defer func() {
		if g.destroyed && g.release != nil {
			g.release()
			g.release = nil
		}
	}()
	if g.keepalive != nil && g.keepalive.Process != nil {
		_ = g.keepalive.Process.Kill() // the distribution is terminated next anyway
		_ = g.keepalive.Wait()         // reaps it; its exit status says nothing
	}
	if r := g.p.wsl(ctx, []string{"--terminate", g.name}, nil); r.Err != nil {
		return failure("wsl --terminate "+g.name, r)
	}
	if r := g.p.wsl(ctx, []string{"--unregister", g.name}, nil); r.Err != nil || r.Exit != 0 {
		// Unregistered already (an earlier Destroy that failed after it) is fine.
		if !g.registered(ctx) {
			g.destroyed = true
			return errors.Join(netErr, os.RemoveAll(g.dir))
		}
		return errors.Join(netErr, failure("wsl --unregister "+g.name, r))
	}
	g.destroyed = true
	return errors.Join(netErr, os.RemoveAll(g.dir))
}

// registered reports whether WSL still lists the distribution.
func (g *wslGuest) registered(ctx context.Context) bool {
	r := g.p.wsl(ctx, []string{"-l", "-q"}, nil)
	for _, line := range strings.Split(strings.ReplaceAll(string(r.Output), "\x00", ""), "\n") {
		if strings.EqualFold(strings.TrimSpace(line), g.name) {
			return true
		}
	}
	return false
}
