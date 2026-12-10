package guest

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/BryanSant/syre/internal/scratch"
)

// containerProvisioner makes disposable guests as containers of Podman or Docker. The
// base image is prepared once (setupScript run in it) into a local image; each guest is
// a container of it, removed when destroyed. Podman boots systemd in it
// (--systemd=always); Docker runs it without an init.
type containerProvisioner struct {
	kind   Kind
	bin    string
	lookFn func(string) (string, error)

	mu sync.Mutex // one prepare at a time (two proofs of one image build it once)
	// inits remembers, per prepared tag, whether it has systemd to boot.
	inits sync.Map
}

func newContainerProvisioner(kind Kind) *containerProvisioner {
	bin := "docker"
	if kind == KindPodman {
		bin = "podman"
	}
	return &containerProvisioner{kind: kind, bin: bin, lookFn: exec.LookPath}
}

func (p *containerProvisioner) Kind() Kind { return p.kind }

func (p *containerProvisioner) resolve() (string, error) { return p.lookFn(p.bin) }

func (p *containerProvisioner) Available(context.Context) bool {
	_, err := p.resolve()
	return err == nil
}

// preparedTag is the local image a base is prepared into.
func preparedTag(img Image) string { return "localhost/syre-proof:" + preparedKey(img.Ref, img.Arch) }

// containerfile prepares a base image: setupScript in exec form (JSON-quoted, so the
// script needs no escaping for the Containerfile's own syntax).
func containerfile(base string) string {
	script, err := json.Marshal(setupScript)
	if err != nil {
		panic(err) // a string always marshals
	}
	return "FROM " + base + "\nRUN [\"/bin/sh\", \"-c\", " + string(script) + "]\n"
}

func (p *containerProvisioner) Create(ctx context.Context, img Image) (Disposable, error) {
	if strings.TrimSpace(img.Ref) == "" {
		return nil, fmt.Errorf("a disposable guest needs a base image")
	}
	bin, err := p.resolve()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p.bin, err)
	}
	tag, systemd, err := p.prepare(ctx, bin, img)
	if err != nil {
		return nil, err
	}
	name := randomName()
	args := []string{"run", "-d", "--rm", "--name", name, "--hostname", "syre-proof", "--label", "syre.proof=1",
		"--cap-add", "NET_ADMIN", "--cap-add", "NET_RAW"}
	if systemd {
		args = append(args, "--systemd=always", tag, "/sbin/init")
	} else {
		args = append(args, tag, "sleep", "infinity")
	}
	if r := runCmd(ctx, bin, args, nil, nil); r.Err != nil || r.Exit != 0 {
		return nil, failure(p.bin+" run "+img.Ref, r)
	}
	g := &containerGuest{kind: p.kind, bin: bin, name: name}
	if systemd {
		if err := waitSystemd(ctx, g); err != nil {
			cctx, cancel := cleanupContext(ctx)
			defer cancel()
			if derr := g.Destroy(cctx); derr != nil {
				err = fmt.Errorf("%w (and removing it: %w)", err, derr)
			}
			return nil, err
		}
	}
	return g, nil
}

// prepare builds the prepared image of img unless the runtime has it, and says whether
// the guest can boot systemd (Podman, and the prepared image has it).
func (p *containerProvisioner) prepare(ctx context.Context, bin string, img Image) (string, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	tag := preparedTag(img)
	if r := runCmd(ctx, bin, []string{"image", "inspect", tag}, nil, nil); r.Err != nil || r.Exit != 0 {
		dir, err := scratch.MkdirTemp("syre-proof-build-")
		if err != nil {
			return "", false, err
		}
		defer func() {
			_ = os.RemoveAll(dir) // one left behind, the next syred's scratch.Own removes
		}()
		file := filepath.Join(dir, "Containerfile")
		if err := os.WriteFile(file, []byte(containerfile(img.Ref)), 0o600); err != nil {
			return "", false, err
		}
		args := []string{"build", "-t", tag, "-f", file}
		if img.Arch != "" {
			args = append(args, "--platform", "linux/"+img.Arch)
		}
		if r := runCmd(ctx, bin, append(args, dir), nil, nil); r.Err != nil || r.Exit != 0 {
			return "", false, failure("prepare a guest of "+img.Ref+" ("+p.bin+" build)", r)
		}
	}
	if p.kind != KindPodman {
		return tag, false, nil
	}
	if v, ok := p.inits.Load(tag); ok {
		return tag, v.(bool), nil
	}
	r := runCmd(ctx, bin, []string{"run", "--rm", "--entrypoint", "/bin/sh", tag, "-c",
		"test -x /lib/systemd/systemd || test -x /usr/lib/systemd/systemd"}, nil, nil)
	if r.Err != nil {
		return "", false, failure("inspect the prepared guest of "+img.Ref, r)
	}
	systemd := r.Exit == 0
	p.inits.Store(tag, systemd)
	return tag, systemd, nil
}

// containerGuest is one disposable container.
type containerGuest struct {
	kind Kind
	bin  string
	name string

	mu        sync.Mutex
	destroyed bool
}

func (g *containerGuest) Backend() Kind { return g.kind }

func (g *containerGuest) Exec(ctx context.Context, r ExecRequest) ExecResult {
	if len(r.Argv) == 0 {
		return ExecResult{Exit: -1, Err: fmt.Errorf("no command")}
	}
	user := r.User
	if user == "" {
		user = "root"
	}
	args := []string{"exec", "-i", "-u", user}
	if r.Dir != "" {
		args = append(args, "-w", r.Dir)
	}
	for _, kv := range r.Env {
		args = append(args, "-e", kv)
	}
	args = append(append(args, g.name), r.Argv...)
	return runCmd(ctx, g.bin, args, nil, r.Stdin)
}

func (g *containerGuest) Destroy(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.destroyed {
		return nil
	}
	args := []string{"rm", "-f", g.name}
	if g.kind == KindPodman {
		args = []string{"rm", "-f", "-t", "0", g.name}
	}
	r := runCmd(ctx, g.bin, args, nil, nil)
	if r.Err != nil || r.Exit != 0 {
		// Already gone (it ran with --rm) is fine.
		if exists := runCmd(ctx, g.bin, []string{"container", "inspect", g.name}, nil, nil); exists.Err == nil && exists.Exit != 0 {
			g.destroyed = true
			return nil
		}
		return failure("remove guest "+g.name, r)
	}
	g.destroyed = true
	return nil
}
