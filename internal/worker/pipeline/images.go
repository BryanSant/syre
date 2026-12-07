package pipeline

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/pipeline/spec"
	"github.com/BryanSant/syre/internal/protocol"
)

// Images of a pipeline run at a commit (docs/design/factory.md, "Images"). Once every
// step passed, each [[image]] is built from the worktree with the machine's container
// runtime (rootless Podman first, then Docker: internal/worker/container) and saved as
// an archive, as one more step of the run ("image:<name>"), so a failing build fails the
// run with its output and a digest like any step. The archive is unpacked into an OCI
// image layout beside the worktree; after the run passed, every blob of the image (its
// manifest, config and layers) is uploaded to the hub's blob store over the link, exactly
// like an artifact, and the passed result lists the image. The hub then puts it into its
// registry as <project>/<name>, tagged with the commit. The link is the one path every
// machine has (machines the hub attaches to may have no route to its HTTP port), so no
// machine needs a registry credential or HTTPS to push.

// Image is one image a run built, unpacked into a layout.
type Image struct {
	Name   string
	Layout *oci.Layout
	Root   oci.Descriptor
	// Platform is its os/arch, from its config.
	Platform string
}

// Protocol is the image as a pipeline.result lists it.
func (im Image) Protocol() protocol.PipelineImage {
	return protocol.PipelineImage{Name: im.Name, Digest: string(im.Root.Digest), MediaType: im.Root.MediaType, Size: im.Root.Size, Platform: im.Platform}
}

// Blobs are the image's content as files to upload: every blob its root reaches, then
// the root manifest itself.
func (im Image) Blobs(ctx context.Context) ([]Artifact, error) {
	var out []Artifact
	err := oci.Walk(ctx, im.Layout, im.Root, func(d oci.Descriptor, _ oci.WalkKind) error {
		out = append(out, Artifact{Step: spec.ImageStepName(im.Name), Name: im.Name + "@" + shortDigest(string(d.Digest)),
			Path: string(d.Digest), File: im.Layout.BlobPath(d.Digest), Digest: blob.Digest(d.Digest), Size: d.Size})
		return nil
	})
	return out, err
}

func shortDigest(d string) string {
	h := strings.TrimPrefix(d, "sha256:")
	if len(h) > 12 {
		h = h[:12]
	}
	return h
}

// imageBuild is how the run builds its images.
type imageBuild struct {
	rt protocol.ContainerRuntime
	// dir holds each image's archive and layout (beside the worktree, removed with the
	// run's directory).
	dir    string
	runSID string
	built  []Image
}

// tag is the name an image is built under on this machine, for this run only (two runs
// of one repo may build at once); it is removed once the image is saved.
func (b *imageBuild) tag(name string) string {
	return "localhost/syre-build/" + name + ":" + strings.ToLower(b.runSID)
}

func (b *imageBuild) archive(name string) string { return filepath.Join(b.dir, name+".tar") }

// command is the shell command of the step that builds im in the worktree (the step's
// working directory) and saves it as an archive.
func (b *imageBuild) command(im spec.Image) string {
	q := shellQuote
	rt, tag := q(b.rt.Path), q(b.tag(im.Name))
	var cmd strings.Builder
	fmt.Fprintf(&cmd, "%s build -f %s -t %s", rt, q(spec.ArtifactPath(im.Containerfile)), tag)
	if im.Target != "" {
		fmt.Fprintf(&cmd, " --target %s", q(im.Target))
	}
	for _, k := range slices.Sorted(maps.Keys(im.Args)) {
		fmt.Fprintf(&cmd, " --build-arg %s", q(k+"="+im.Args[k]))
	}
	fmt.Fprintf(&cmd, " %s", q(im.BuildContext()))
	save := fmt.Sprintf("%s save -o %s %s", rt, q(b.archive(im.Name)), tag)
	if b.rt.Name == "podman" {
		save = fmt.Sprintf("%s save --format oci-archive -o %s %s", rt, q(b.archive(im.Name)), tag)
	}
	// The run's tag goes whatever happened; the step's exit is the build's and save's.
	fmt.Fprintf(&cmd, " && %s; rc=$?; %s rmi %s >/dev/null 2>&1; exit $rc", save, rt, tag)
	return cmd.String()
}

// unpack reads the archive the step saved into a layout and records the image (the
// step's Check: a build that saved nothing usable fails its step).
func (b *imageBuild) unpack(ctx context.Context, name string) error {
	arch := b.archive(name)
	a, err := oci.OpenArchive(arch)
	if err != nil {
		return fmt.Errorf("image %s: the saved archive: %w", name, err)
	}
	defer func() {
		_ = a.Close()       // opened read-only: nothing to lose
		_ = os.Remove(arch) // the layout holds the image now; the run's directory goes with the run anyway
	}()
	root, err := oci.Root(ctx, a, "")
	if err != nil {
		return fmt.Errorf("image %s: %w", name, err)
	}
	root.Annotations = nil
	l, err := oci.CreateLayout(filepath.Join(b.dir, name))
	if err != nil {
		return err
	}
	if err := oci.Transfer(ctx, a, root, l); err != nil {
		return fmt.Errorf("image %s: %w", name, err)
	}
	im := Image{Name: name, Layout: l, Root: root}
	if kind, _ := oci.KindOf(root.MediaType); kind == oci.KindImage {
		if p, err := oci.ImagePlatform(ctx, l, root); err == nil {
			im.Platform = p.OS + "/" + p.Architecture
		}
	}
	b.built = append(b.built, im)
	return nil
}

// uploadImages puts every blob of a passed run's images into the hub's blob store.
func uploadImages(ctx context.Context, upload func(context.Context, []Artifact) error, images []Image) error {
	if upload == nil {
		return errors.New("the run built images but this machine has no way to upload them")
	}
	for _, im := range images {
		blobs, err := im.Blobs(ctx)
		if err != nil {
			return fmt.Errorf("image %s: %w", im.Name, err)
		}
		if err := upload(ctx, blobs); err != nil {
			return fmt.Errorf("pushing image %s to the hub failed: %w", im.Name, err)
		}
	}
	return nil
}

// shellQuote quotes s for sh.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
