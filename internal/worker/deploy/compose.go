package deploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/container"
	"github.com/BryanSant/syre/internal/worker/guard"
)

// Compose services (docs/design/factory.md, "Compose services"). A compose service is a
// compose project of images the pipeline built, run like a binary service: as a systemd
// user unit in syre-deploys.slice, behind the same health gate, rolled back the same way.
//
//   - Its images are fetched from the hub's blob store over the link (manifest, config and
//     layers by digest, scoped to the deploy like an artifact; no registry, no HTTPS, no
//     credential), written as an oci-archive and loaded into the machine's container
//     runtime (`podman load`, `docker load`) under their local name, tagged with the
//     release. An image the runtime holds already (by digest) is only tagged.
//   - The release directory holds the compose file as the release pinned it (each mapped
//     service's image: <local name>@<digest>) and the secrets file.
//   - The unit runs the compose project in the foreground (`<compose> -p <project> -f
//     current/<service>/compose.yaml up --no-build --remove-orphans`): the unit is active
//     while the project runs, its containers' output goes to the unit's journal (where the
//     gate's log tail and the log checks read it), and stopping the unit takes the project
//     down (ExecStop: `down`). The secret set reaches the compose command's environment
//     (EnvironmentFile), for the compose file's ${VAR} and environment: entries.
//   - Before the current link switches, the units of the compose services that ran are
//     stopped, so `down` reads the compose file of the release that started them.

// composeFile is a compose service's compose file in its release directory.
const composeFile = "compose.yaml"

// Containers is the machine's container runtime and the compose command that drives it.
type Containers struct {
	Runtime protocol.ContainerRuntime
	// Compose is the compose command, as an argv prefix (internal/worker/container.ComposeCommand).
	Compose []string
}

// DetectContainers finds this machine's preferred container runtime and its compose
// command.
func DetectContainers(ctx context.Context) (Containers, error) {
	rt, ok := container.Preferred(container.Detect(ctx))
	if !ok {
		return Containers{}, errors.New("this machine has no container runtime (Podman or Docker) to run compose services")
	}
	argv, err := container.ComposeCommand(ctx, rt)
	if err != nil {
		return Containers{}, err
	}
	return Containers{Runtime: rt, Compose: argv}, nil
}

// composeProject is the compose project name of a service in e: lower-case letters,
// digits, '-' and '_' (the project key, environment and service names are already).
func composeProject(e envDir, service string) string {
	return "syre-" + e.project + "-" + e.environment + "-" + service
}

// composeUnit is the text of a compose service's unit.
func composeUnit(e envDir, sv protocol.DeployService, releaseSID string, oomAdj int, c Containers) string {
	file := filepath.Join(e.serviceDir(sv.Name), composeFile)
	args := func(verb ...string) string {
		argv := append(slices.Clone(c.Compose), "-p", composeProject(e, sv.Name), "-f", file)
		argv = append(argv, verb...)
		words := make([]string, len(argv))
		for i, a := range argv {
			words[i] = execQuote(a)
		}
		return strings.Join(words, " ")
	}
	var b strings.Builder
	b.WriteString("# Written by syred for a deploy (docs/design/factory.md, \"Compose services\").\n")
	b.WriteString("# The next deploy of this environment rewrites it: do not edit.\n")
	b.WriteString("[Unit]\n")
	fmt.Fprintf(&b, "Description=%s\n", specifierEscape(fmt.Sprintf("Syre deploy %s/%s: %s (compose)", e.project, e.environment, sv.Name)))
	b.WriteString("\n[Service]\nType=simple\n")
	fmt.Fprintf(&b, "Slice=%s\n", guard.DeploySlice)
	fmt.Fprintf(&b, "WorkingDirectory=%s\n", specifierEscape(e.serviceDir(sv.Name)))
	fmt.Fprintf(&b, "Environment=SYRE_RELEASE=%s SYRE_SERVICE=%s\n", releaseSID, sv.Name)
	// The compose command finds the runtime (podman-compose runs `podman`) on PATH.
	fmt.Fprintf(&b, "Environment=%s\n", execQuote("PATH="+filepath.Dir(c.Runtime.Path)+":/usr/local/bin:/usr/bin:/bin"))
	if len(sv.Secrets) > 0 || sv.SecretSet != "" {
		fmt.Fprintf(&b, "EnvironmentFile=%s\n", specifierEscape(filepath.Join(e.serviceDir(sv.Name), secretsFile)))
	}
	fmt.Fprintf(&b, "ExecStart=%s\n", args("up", "--no-build", "--remove-orphans"))
	fmt.Fprintf(&b, "ExecStop=%s\n", args("down"))
	b.WriteString("TimeoutStopSec=90\n")
	b.WriteString("Restart=on-failure\nRestartSec=2\n")
	fmt.Fprintf(&b, "OOMScoreAdjust=%d\n", oomAdj)
	b.WriteString("\n[Install]\nWantedBy=default.target\n")
	return b.String()
}

// containers returns the machine's runtime and compose command, found once.
func (a *Applier) containers(ctx context.Context) (Containers, error) {
	a.foundMu.Lock()
	defer a.foundMu.Unlock()
	if a.found != nil {
		return *a.found, nil
	}
	c, err := a.detect(ctx)
	if err != nil {
		return Containers{}, err
	}
	a.found = &c
	return c, nil
}

// runtime runs the container runtime as the services' units do: with the home of the
// user's passwd entry (whatever $HOME syred has), so the images it loads are in the
// storage the compose projects read.
func (a *Applier) runtime(ctx context.Context, c Containers, args ...string) ([]byte, error) {
	if a.home == "" {
		return a.run.Run(ctx, c.Runtime.Path, args...)
	}
	return a.run.Run(ctx, "env", append([]string{"HOME=" + a.home, c.Runtime.Path}, args...)...)
}

// hasCompose reports whether any service is a compose service.
func hasCompose(services []protocol.DeployService) bool {
	return slices.ContainsFunc(services, func(sv protocol.DeployService) bool { return sv.Kind == protocol.ServiceCompose })
}

// ensureImage makes the runtime hold im under its local name, tagged with the release:
// an image it has (by digest) is tagged; otherwise it is fetched over the link into a
// layout, written as an oci-archive and loaded.
func (a *Applier) ensureImage(ctx context.Context, e envDir, deployID, rel string, im protocol.DeployImage, c Containers) error {
	pinned := im.Pinned()
	tagged := im.Ref + ":" + rel
	if _, err := a.runtime(ctx, c, "image", "inspect", "--format", "{{.Id}}", pinned); err == nil {
		if _, err := a.runtime(ctx, c, "tag", pinned, tagged); err != nil {
			return fmt.Errorf("tagging image %s: %w", im.Name, err)
		}
		return nil
	}
	root := oci.Descriptor{MediaType: im.MediaType, Digest: blob.Digest(im.Digest), Size: im.Size}
	dir := filepath.Join(e.dir, ".images", root.Digest.Hex())
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			a.logger.Warn("deploy: removing a fetched image's files failed", "dir", dir, "err", err)
		}
	}()
	l, err := oci.CreateLayout(filepath.Join(dir, "layout"))
	if err != nil {
		return err
	}
	name := tagged
	if im.External {
		// Pulled from its registry: only this machine's image of an index, which the
		// runtime then knows by the image's own digest, so it is named by the pinned tag.
		if root, err = a.pullExternal(ctx, deployID, im, l); err != nil {
			return fmt.Errorf("pulling image %s: %w", im.Reference, err)
		}
		name = pinned
	} else if err := a.fetchImage(ctx, deployID, l, root); err != nil {
		return fmt.Errorf("fetching image %s: %w", im.Name, err)
	}
	if kind, _ := oci.KindOf(root.MediaType); kind == oci.KindImage {
		if p, err := oci.ImagePlatform(ctx, l, root); err == nil && p.Architecture != "" && p.Architecture != runtime.GOARCH {
			return fmt.Errorf("image %s is built for %s; this machine is %s/%s", im.Name, p, runtime.GOOS, runtime.GOARCH)
		}
	}
	archive := filepath.Join(dir, "image.tar")
	f, err := os.OpenFile(archive, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	err = oci.WriteArchive(ctx, f, l, root, name)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("writing image %s for the runtime: %w", im.Name, err)
	}
	if _, err := a.runtime(ctx, c, "load", "-i", archive); err != nil {
		return fmt.Errorf("loading image %s into %s: %w", im.Name, c.Runtime.Name, err)
	}
	if im.External {
		if _, err := a.runtime(ctx, c, "tag", pinned, tagged); err != nil {
			return fmt.Errorf("tagging image %s: %w", im.Name, err)
		}
	}
	if _, err := a.runtime(ctx, c, "image", "inspect", "--format", "{{.Id}}", pinned); err != nil {
		return fmt.Errorf("%s loaded image %s but does not find it by its digest (%s): Docker's classic image store drops a loaded image's digest; use Podman, or Docker's containerd image store", c.Runtime.Name, im.Name, im.Digest)
	}
	return nil
}

// pullExternal pulls an external image from its registry into the layout with Syre's
// client, this machine's platform only, signing in with what the hub hands out for it
// (asked again once it expires), and returns what it pulled (the image of an index).
func (a *Applier) pullExternal(ctx context.Context, deployID string, im protocol.DeployImage, l *oci.Layout) (oci.Descriptor, error) {
	ref, err := oci.ParseReference(im.Reference)
	if err != nil {
		return oci.Descriptor{}, err
	}
	if ref.Digest != blob.Digest(im.Digest) {
		return oci.Descriptor{}, fmt.Errorf("%s is not pinned to %s", im.Reference, im.Digest)
	}
	c := &oci.Client{HTTP: a.registries, Credentials: &hubCredential{ask: a.credential, deployID: deployID, reference: im.Reference, now: a.now},
		UserAgent: "syred"}
	return c.Pull(ctx, ref, l, oci.PullOptions{Platform: &oci.Platform{OS: "linux", Architecture: runtime.GOARCH}})
}

// hubCredential is an external image's credential source on a target: what the hub
// hands out for the image (deploy.credential), kept until shortly before it expires.
type hubCredential struct {
	ask       func(ctx context.Context, deployID, reference string) (protocol.DeployCredential, error)
	deployID  string
	reference string
	now       func() time.Time

	mu   sync.Mutex
	have *protocol.DeployCredential
}

// hubCredentialMargin is how long before it expires a credential is asked for again.
const hubCredentialMargin = 30 * time.Second

func (h *hubCredential) Credential(ctx context.Context, _ string) (oci.Credential, bool, error) {
	if h.ask == nil {
		return oci.Credential{}, false, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.have == nil || (!h.have.ExpiresAt.IsZero() && h.now().After(h.have.ExpiresAt.Add(-hubCredentialMargin))) {
		c, err := h.ask(ctx, h.deployID, h.reference)
		if err != nil {
			return oci.Credential{}, false, err
		}
		h.have = &c
	}
	if h.have.Anonymous {
		return oci.Credential{}, false, nil
	}
	return oci.Credential{Username: h.have.Username, Password: h.have.Password, Token: h.have.Token}, true, nil
}

// fetchImage downloads root and everything it reaches over the link, straight into the
// layout (each blob is checked against its digest as it lands), skipping what it holds.
func (a *Applier) fetchImage(ctx context.Context, deployID string, l *oci.Layout, root oci.Descriptor) error {
	seen := map[blob.Digest]bool{}
	var visit func(d oci.Descriptor) error
	visit = func(d oci.Descriptor) error {
		if seen[d.Digest] || !d.Distributable() {
			return nil
		}
		seen[d.Digest] = true
		if have, err := l.Exists(ctx, d); err != nil {
			return err
		} else if !have {
			if _, err := a.download(ctx, deployID, string(d.Digest), l.BlobPath(d.Digest)); err != nil {
				return fmt.Errorf("%s: %w", d.Digest, err)
			}
		}
		if _, ok := oci.KindOf(d.MediaType); !ok {
			return nil
		}
		body, err := os.ReadFile(l.BlobPath(d.Digest))
		if err != nil {
			return err
		}
		p, err := oci.ParseManifest(d.MediaType, body)
		if err != nil {
			return err
		}
		for _, c := range append(slices.Clone(p.Manifests), p.Blobs...) {
			if err := visit(c); err != nil {
				return err
			}
		}
		return nil
	}
	return visit(root)
}

// stopCompose stops the units of the compose services the environment runs now (their
// ExecStop takes each project down with the compose file that started it), before the
// current link moves. A unit that will not stop is logged: the switch goes on.
func (a *Applier) stopCompose(ctx context.Context, e envDir, st *State) {
	if st.Current == "" {
		return
	}
	m, err := readManifest(e, st.Current)
	if err != nil {
		return
	}
	for _, sv := range m.Services {
		if sv.Kind != protocol.ServiceCompose {
			continue
		}
		u := UnitName(e.project, e.environment, sv.Name)
		if !slices.Contains(st.Units, u) {
			continue
		}
		if _, err := a.run.Run(ctx, "systemctl", "--user", "stop", u); err != nil {
			a.logger.Warn("deploy: stopping a compose service before the switch failed", "unit", u, "err", err)
		}
	}
}

// untagImages removes the release tags of the images pruned releases loaded (an image
// whose last tag goes, and that no container uses, leaves the runtime).
func (a *Applier) untagImages(ctx context.Context, pruned []Manifest, rels []string) {
	if len(pruned) == 0 {
		return
	}
	c, err := a.containers(ctx)
	if err != nil {
		return
	}
	for i, m := range pruned {
		for _, sv := range m.Services {
			for _, im := range sv.Images {
				if _, err := a.runtime(ctx, c, "rmi", im.Ref+":"+rels[i]); err != nil {
					a.logger.Debug("deploy: untagging a pruned release's image failed", "image", im.Ref+":"+rels[i], "err", err)
				}
			}
		}
	}
}

// validateCompose checks a compose service of a deploy.apply.
func validateCompose(where string, sv protocol.DeployService) []error {
	var errs []error
	if strings.TrimSpace(sv.Compose) == "" || len(sv.Compose) > 2*protocol.DeployFileMax {
		errs = append(errs, fmt.Errorf("%s: the compose file is empty or too large", where))
	}
	if len(sv.Images) == 0 {
		errs = append(errs, fmt.Errorf("%s: a compose service pins at least one image", where))
	}
	for _, im := range sv.Images {
		if _, err := blob.ParseDigest(im.Digest); err != nil {
			errs = append(errs, fmt.Errorf("%s: image %s: %w", where, im.Name, err))
		}
		if im.External {
			if ref, err := oci.ParseReference(im.Reference); err != nil || string(ref.Digest) != im.Digest {
				errs = append(errs, fmt.Errorf("%s: image %s: %q is not a reference pinned to %s", where, im.Name, im.Reference, im.Digest))
			}
		} else if _, ok := oci.KindOf(im.MediaType); !ok {
			errs = append(errs, fmt.Errorf("%s: image %s: %q is not a manifest type", where, im.Name, im.MediaType))
		}
		// The local name is never a registry the runtime could pull from instead.
		if ref, err := oci.ParseReference(im.Pinned()); err != nil || ref.Registry != "localhost" || im.Ref != ref.Registry+"/"+ref.Repository {
			errs = append(errs, fmt.Errorf("%s: image %s: %q is not a local name (localhost/…)", where, im.Name, im.Ref))
		}
	}
	return errs
}

// hasComposeIn reports whether any manifest has a compose service.
func hasComposeIn(ms []Manifest) bool {
	return slices.ContainsFunc(ms, func(m Manifest) bool { return hasCompose(m.Services) })
}
