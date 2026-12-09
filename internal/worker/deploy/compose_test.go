package deploy

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/oci/ocitest"
	"github.com/BryanSant/syre/internal/protocol"
)

// fakeRuntime is Podman as the applier drives it for compose services (image inspect,
// tag, load, rmi), over the fake service manager for everything else. A loaded archive
// is opened as Podman would: the image it holds is then known by its local name and its
// manifest digest.
type fakeRuntime struct {
	*fakeSystemd
	mu     sync.Mutex
	images map[string]bool // "<ref>@<digest>" and "<ref>:<tag>" the runtime holds
	loads  int
	// dropDigest: like Docker's classic store, a loaded image is not known by its digest.
	dropDigest bool
}

const fakePodman = "/usr/bin/podman"

func (f *fakeRuntime) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name == "env" { // env HOME=<passwd home> <runtime> …: the user's units' storage
		if !strings.HasPrefix(args[0], "HOME=") {
			return nil, fmt.Errorf("env %v", args)
		}
		name, args = args[1], args[2:]
	}
	if name != fakePodman {
		return f.fakeSystemd.Run(ctx, name, args...)
	}
	f.fakeSystemd.mu.Lock()
	f.fakeSystemd.calls = append(f.fakeSystemd.calls, name+" "+strings.Join(args, " "))
	f.fakeSystemd.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	switch args[0] {
	case "image": // image inspect --format {{.Id}} <ref>
		if f.images[args[len(args)-1]] {
			return []byte("abc\n"), nil
		}
		return nil, errors.New("Error: " + args[len(args)-1] + ": image not known")
	case "tag":
		if !f.images[args[1]] {
			return nil, errors.New("no such image")
		}
		f.images[args[2]] = true
	case "load":
		a, err := oci.OpenArchive(args[2])
		if err != nil {
			return nil, err
		}
		defer a.Close()
		root, err := oci.Root(ctx, a, "")
		if err != nil {
			return nil, err
		}
		// Every blob must be in the archive, checked against its digest.
		if err := oci.Walk(ctx, a, root, func(d oci.Descriptor, _ oci.WalkKind) error { return nil }); err != nil {
			return nil, err
		}
		name := root.Annotations[oci.AnnotationRefName]
		f.loads++
		f.images[name] = true
		if !f.dropDigest {
			f.images[name[:strings.LastIndexByte(name, ':')]+"@"+string(root.Digest)] = true
		}
		return []byte("Loaded image: " + name + "\n"), nil
	case "rmi":
		delete(f.images, args[1])
	}
	return nil, nil
}

// testImage is an image in the fake hub's blob store: its manifest, config and layer.
type testImage struct {
	root  oci.Descriptor
	blobs []string
}

// image puts an image of arch into the harness's blob store.
func (h *harness) image(arch, content string) testImage {
	h.t.Helper()
	put := func(b []byte, mediaType string) oci.Descriptor {
		d := oci.Descriptor{MediaType: mediaType, Digest: blob.DigestOf(b), Size: int64(len(b))}
		h.mu.Lock()
		h.blobs[string(d.Digest)] = b
		h.mu.Unlock()
		return d
	}
	cfg := put([]byte(fmt.Sprintf(`{"architecture":%q,"os":"linux","config":{"Cmd":["/web"]}}`, arch)), oci.MediaTypeImageConfig)
	layer := put([]byte(strings.Repeat(content, 100)), oci.MediaTypeImageLayer)
	m, err := json.Marshal(oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageManifest, Config: cfg, Layers: []oci.Descriptor{layer}})
	if err != nil {
		h.t.Fatal(err)
	}
	return testImage{root: put(m, oci.MediaTypeImageManifest), blobs: []string{string(cfg.Digest), string(layer.Digest)}}
}

const testCompose = `services:
  web:
    image: localhost/factory/web@%s
    environment:
      DB_PASSWORD: ${DB_PASSWORD}
  cache:
    image: docker.io/library/redis:7
`

// composeRelease is a deploy.apply of release rel with one compose service, shop, whose
// compose service web runs img.
func (h *harness) composeRelease(deployID, rel string, img testImage) protocol.DeployApply {
	return protocol.DeployApply{
		DeployID: deployID, DeploySID: "dp" + deployID, Project: "Factory", Environment: "staging",
		ReleaseID: "id-" + rel, ReleaseSID: rel, ReleaseDir: rel,
		Services: []protocol.DeployService{{
			Name: "shop", Kind: protocol.ServiceCompose, Repo: "shop", SHA: "abc",
			Compose: fmt.Sprintf(testCompose, img.root.Digest),
			Images: []protocol.DeployImage{{Service: "web", Name: "web", Ref: "localhost/factory/web", Reference: "factory/web:abc",
				Digest: string(img.root.Digest), MediaType: img.root.MediaType, Size: img.root.Size, Blobs: img.blobs, Platform: "linux/" + runtime.GOARCH}},
			Health:    &protocol.DeployHealth{HTTP: h.health.URL + "/healthz", IntervalMS: 20, TimeoutMS: 500, StartGraceMS: 10},
			SecretSet: "shop", Secrets: protocol.SecretValues{"DB_PASSWORD": testSecret},
		}},
	}
}

// composeHarness is a harness whose machine has Podman and podman-compose.
func composeHarness(t *testing.T) (*harness, *fakeRuntime) {
	t.Helper()
	h := newHarness(t)
	rt := &fakeRuntime{fakeSystemd: h.sd, images: map[string]bool{}}
	a := NewApplier(Config{
		Root: h.root, UnitDir: h.unitDir, Runner: rt, NoHealthGrace: h.a.noHealthGrace, Download: h.download,
		Report: h.a.report, Status: h.a.status, Logger: h.a.logger,
		Containers: func(context.Context) (Containers, error) {
			return Containers{Runtime: protocol.ContainerRuntime{Name: "podman", Path: fakePodman, Rootless: true},
				Compose: []string{"/usr/bin/podman-compose"}}, nil
		},
	})
	a.refusal = ""
	h.a = a
	return h, rt
}

// A compose service: its image is fetched over the link by digest (manifest, config and
// layer), loaded into the runtime under its local name, and its project runs as a user
// unit behind the health gate. A second release of the same image fetches nothing; a
// release that fails its gate goes back, the compose project taken down with the file
// that started it first.
func TestComposeServiceLoadsItsImageAndRunsTheProject(t *testing.T) {
	h, rt := composeHarness(t)
	img := h.image(runtime.GOARCH, "v1 layer ")
	res := h.apply(h.composeRelease("d1", "rl1", img))
	if res.State != protocol.DeploySucceeded || res.Health != protocol.HealthPassed {
		t.Fatalf("result %+v\n%s", res, h.sd.all())
	}
	if h.gets.Load() != 3 || rt.loads != 1 {
		t.Fatalf("%d downloads, %d loads", h.gets.Load(), rt.loads)
	}
	pinned := "localhost/factory/web@" + string(img.root.Digest)
	if !rt.images[pinned] || !rt.images["localhost/factory/web:rl1"] {
		t.Fatalf("the runtime holds %v", rt.images)
	}
	e := h.env()
	compose, err := os.ReadFile(filepath.Join(e.release("rl1"), "shop", composeFile))
	if err != nil || !strings.Contains(string(compose), "image: "+pinned) {
		t.Fatalf("compose file %q %v", compose, err)
	}
	if fi, err := os.Stat(filepath.Join(e.release("rl1"), "shop", secretsFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("secrets file %v %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(e.dir, ".images")); err == nil {
		if ents, _ := os.ReadDir(filepath.Join(e.dir, ".images")); len(ents) > 0 {
			t.Fatalf("fetched image files left behind: %v", ents)
		}
	}
	unit := UnitName(e.project, "staging", "shop")
	text, err := os.ReadFile(filepath.Join(h.unitDir, unit))
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(e.current(), "shop", composeFile)
	for _, want := range []string{
		"Slice=syre-deploys.slice\n",
		"WorkingDirectory=" + filepath.Join(e.current(), "shop") + "\n",
		"EnvironmentFile=" + filepath.Join(e.current(), "shop", secretsFile) + "\n",
		`ExecStart="/usr/bin/podman-compose" "-p" "` + composeProject(e, "shop") + `" "-f" "` + file + `" "up" "--no-build" "--remove-orphans"` + "\n",
		`ExecStop="/usr/bin/podman-compose" "-p" "` + composeProject(e, "shop") + `" "-f" "` + file + `" "down"` + "\n",
		`Environment="PATH=/usr/bin:/usr/local/bin:/usr/bin:/bin"` + "\n",
		"Restart=on-failure\n",
		"OOMScoreAdjust=",
	} {
		if !strings.Contains(string(text), want) {
			t.Fatalf("unit lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(string(text), testSecret) || strings.Contains(string(compose), testSecret) {
		t.Fatal("a secret value in the unit or the compose file")
	}

	// The same image in the next release: nothing is fetched or loaded, it is tagged.
	gets := h.gets.Load()
	if res := h.apply(h.composeRelease("d2", "rl2", img)); res.State != protocol.DeploySucceeded {
		t.Fatalf("second %+v", res)
	}
	if h.gets.Load() != gets || rt.loads != 1 || !rt.images["localhost/factory/web:rl2"] {
		t.Fatalf("second release fetched %d, loaded %d, images %v", h.gets.Load()-gets, rt.loads, rt.images)
	}

	// A third release fails its gate: back on rl2, its project stopped before the switch
	// (so `down` reads rl3's file only after rl3 started it) and started again.
	h.healthy.Store(false)
	img3 := h.image(runtime.GOARCH, "v3 layer ")
	calls := len(strings.Split(h.sd.all(), "\n"))
	res = h.apply(h.composeRelease("d3", "rl3", img3))
	if res.State != protocol.DeployRolledBack || !res.RolledBack || h.current() != "rl2" {
		t.Fatalf("third %+v, current %s", res, h.current())
	}
	after := strings.Split(h.sd.all(), "\n")[calls:]
	stops := 0
	for _, c := range after {
		if c == "systemctl --user stop "+unit {
			stops++
		}
	}
	if stops != 2 { // before switching to rl3, and before switching back to rl2
		t.Fatalf("%d stops of the compose unit:\n%s", stops, strings.Join(after, "\n"))
	}
	if rt.loads != 2 {
		t.Fatalf("%d loads", rt.loads)
	}
}

// An image built for another architecture, or one the runtime does not know by its
// digest once loaded (Docker's classic store), fails the apply before anything changes.
func TestComposeImageRefusals(t *testing.T) {
	h, rt := composeHarness(t)
	other := "arm64"
	if runtime.GOARCH == "arm64" {
		other = "amd64"
	}
	res := h.apply(h.composeRelease("d1", "rl1", h.image(other, "x")))
	if res.State != protocol.DeployFailed || !strings.Contains(res.Error, "is built for linux/"+other) || h.current() != "" {
		t.Fatalf("other arch: %+v", res)
	}
	rt.dropDigest = true
	res = h.apply(h.composeRelease("d2", "rl2", h.image(runtime.GOARCH, "y")))
	if res.State != protocol.DeployFailed || !strings.Contains(res.Error, "does not find it by its digest") {
		t.Fatalf("digest dropped: %+v", res)
	}
	// A compose service whose image is not a local name is refused before anything runs.
	p := h.composeRelease("d3", "rl3", h.image(runtime.GOARCH, "z"))
	p.Services[0].Images[0].Ref = "docker.io/library/web"
	if res := h.apply(p); res.State != protocol.DeployFailed || !strings.Contains(res.Error, "is not a local name") {
		t.Fatalf("a registry name: %+v", res)
	}
}

// A machine with no container runtime fails a compose deploy with what is missing.
func TestComposeWithoutARuntime(t *testing.T) {
	h, _ := composeHarness(t)
	h.a.detect = func(context.Context) (Containers, error) {
		return Containers{}, errors.New("this machine has no container runtime (Podman or Docker) to run compose services")
	}
	res := h.apply(h.composeRelease("d1", "rl1", h.image(runtime.GOARCH, "x")))
	if res.State != protocol.DeployFailed || !strings.Contains(res.Error, "no container runtime") {
		t.Fatalf("%+v", res)
	}
}

// externalIndex puts into reg an index of two images, this machine's architecture and
// another, and returns its digest and this machine's image's.
func externalIndex(t *testing.T, reg *ocitest.Registry, repo string) (index, mine string) {
	t.Helper()
	image := func(arch string) oci.Descriptor {
		cfg := []byte(fmt.Sprintf(`{"architecture":%q,"os":"linux"}`, arch))
		layer := []byte(strings.Repeat("db "+arch, 50))
		reg.Put(cfg)
		reg.Put(layer)
		m, err := json.Marshal(oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageManifest,
			Config: oci.Descriptor{MediaType: oci.MediaTypeImageConfig, Digest: blob.DigestOf(cfg), Size: int64(len(cfg))},
			Layers: []oci.Descriptor{{MediaType: oci.MediaTypeImageLayer, Digest: blob.DigestOf(layer), Size: int64(len(layer))}}})
		if err != nil {
			t.Fatal(err)
		}
		d := reg.PutManifest(repo, "", oci.MediaTypeImageManifest, m)
		return oci.Descriptor{MediaType: oci.MediaTypeImageManifest, Digest: blob.Digest(d), Size: int64(len(m)),
			Platform: &oci.Platform{OS: "linux", Architecture: arch}}
	}
	other := "arm64"
	if runtime.GOARCH == "arm64" {
		other = "amd64"
	}
	a, b := image(runtime.GOARCH), image(other)
	idx, err := json.Marshal(oci.Index{SchemaVersion: 2, MediaType: oci.MediaTypeImageIndex, Manifests: []oci.Descriptor{b, a}})
	if err != nil {
		t.Fatal(err)
	}
	return reg.PutManifest(repo, "16", oci.MediaTypeImageIndex, idx), string(a.Digest)
}

// A compose service's external image is pulled from its own registry with Syre's client
// (only this machine's image of its index), signing in with the credential the hub hands
// out for it, loaded under its local name tagged with its digest, and run; a second
// release with it pulls nothing. A credential the hub refuses fails the deploy.
func TestComposeExternalImageIsPulledFromItsRegistry(t *testing.T) {
	h, rt := composeHarness(t)
	reg := ocitest.New(t, ocitest.Options{Username: "bryan", Password: "ghp_secret"})
	index, mine := externalIndex(t, reg, "acme/db")
	hubClient := &oci.Client{Credentials: oci.Credentials{reg.Host(): {Username: "bryan", Password: "ghp_secret"}}}
	var asks atomic.Int32
	refuse := false
	h.a.credential = func(ctx context.Context, deployID, reference string) (protocol.DeployCredential, error) {
		asks.Add(1)
		if refuse {
			return protocol.DeployCredential{}, errors.New("the hub gives no credential for " + reference + ": refused")
		}
		ref, err := oci.ParseReference(reference)
		if err != nil {
			return protocol.DeployCredential{}, err
		}
		cred, exp, _, err := hubClient.PullCredential(ctx, ref)
		return protocol.DeployCredential{Token: cred.Token, ExpiresAt: exp}, err
	}
	ext := protocol.DeployImage{Service: "cache", Name: reg.Host() + "/acme/db", External: true, Digest: index,
		Ref: "localhost/" + strings.ReplaceAll(reg.Host(), ":", "-") + "/acme/db", Reference: reg.Host() + "/acme/db@" + index}
	withExternal := func(deployID, rel string, img testImage) protocol.DeployApply {
		p := h.composeRelease(deployID, rel, img)
		p.Services[0].Compose = strings.Replace(p.Services[0].Compose, "docker.io/library/redis:7", ext.Pinned(), 1)
		p.Services[0].Images = append(p.Services[0].Images, ext)
		return p
	}
	img := h.image(runtime.GOARCH, "v1 layer ")
	if res := h.apply(withExternal("d1", "rl1", img)); res.State != protocol.DeploySucceeded {
		t.Fatalf("result %+v\n%s", res, h.sd.all())
	}
	if !rt.images[ext.Pinned()] || !rt.images[ext.Ref+":rl1"] || !rt.images[ext.Ref+"@"+mine] || asks.Load() != 1 || rt.loads != 2 {
		t.Fatalf("the runtime holds %v after %d asks, %d loads", rt.images, asks.Load(), rt.loads)
	}
	if scopes := strings.Join(reg.Scopes, " "); !strings.Contains(scopes, "repository:acme/db:pull") || strings.Contains(scopes, "push") {
		t.Fatalf("scopes %q", scopes)
	}
	compose, err := os.ReadFile(filepath.Join(h.env().release("rl1"), "shop", composeFile))
	if err != nil || !strings.Contains(string(compose), "image: "+ext.Pinned()) {
		t.Fatalf("compose file %q %v", compose, err)
	}
	// Held already: the next release only tags it.
	if res := h.apply(withExternal("d2", "rl2", img)); res.State != protocol.DeploySucceeded || asks.Load() != 1 || rt.loads != 2 {
		t.Fatalf("second %+v asks %d loads %d", res, asks.Load(), rt.loads)
	}
	// Not held, and the hub refuses: the deploy fails before anything changes.
	delete(rt.images, ext.Pinned())
	refuse = true
	res := h.apply(withExternal("d3", "rl3", img))
	if res.State != protocol.DeployFailed || !strings.Contains(res.Error, "refused") || h.current() != "rl2" {
		t.Fatalf("refused %+v", res)
	}
}

// The hub's credential is kept until shortly before it expires, then asked for again.
func TestHubCredentialIsAskedAgainWhenItExpires(t *testing.T) {
	now := time.Now()
	asks := 0
	h := &hubCredential{deployID: "d1", reference: "ghcr.io/acme/db@sha256:x", now: func() time.Time { return now },
		ask: func(context.Context, string, string) (protocol.DeployCredential, error) {
			asks++
			return protocol.DeployCredential{Token: fmt.Sprintf("t%d", asks), ExpiresAt: now.Add(5 * time.Minute)}, nil
		}}
	for range 3 {
		if c, ok, err := h.Credential(context.Background(), "ghcr.io"); err != nil || !ok || c.Token != "t1" {
			t.Fatalf("%v %v %v", c, ok, err)
		}
	}
	now = now.Add(5 * time.Minute)
	if c, _, _ := h.Credential(context.Background(), "ghcr.io"); c.Token != "t2" || asks != 2 {
		t.Fatalf("after expiry %v (%d asks)", c, asks)
	}
	anon := &hubCredential{now: time.Now, ask: func(context.Context, string, string) (protocol.DeployCredential, error) {
		return protocol.DeployCredential{Anonymous: true}, nil
	}}
	if _, ok, err := anon.Credential(context.Background(), "docker.io"); ok || err != nil {
		t.Fatalf("anonymous %v %v", ok, err)
	}
}
