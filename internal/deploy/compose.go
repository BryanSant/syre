package deploy

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
)

// Compose services (docs/design/factory.md, "Compose services"). A deploy file's compose
// service names a compose file in the repo and maps compose services to the images the
// pipeline builds; a release pins the file as it will run: each mapped service's image:
// replaced by the image's local name and digest, so a deploy runs exactly the images the
// passed run built, whatever a tag says later. The target loads each image under its
// local name before it starts the project; the name is never a registry the runtime could
// pull from instead (localhost/…).

// LocalRef is the name a target loads an image under: localhost/<project key>/<name>,
// from its registry reference (<project key>/<name>:<tag>).
func LocalRef(reference string) string {
	r := reference
	if i := strings.LastIndexByte(r, ':'); i > strings.LastIndexByte(r, '/') {
		r = r[:i]
	}
	return "localhost/" + r
}

// deployImage pins one compose service's image.
func deployImage(service string, img pipeline.Image) protocol.DeployImage {
	return protocol.DeployImage{Service: service, Name: img.Name, Ref: LocalRef(img.Reference), Reference: img.Reference,
		Digest: img.Digest, MediaType: img.MediaType, Size: img.ManifestSize, Blobs: slices.Clone(img.Blobs), Platform: img.Platform}
}

// externalImage pins one compose service's external image (a registry's, pinned by
// digest in the deploy file): the target pulls it from its registry and loads it under
// localhost/<registry>/<repository>, a name no runtime pulls from instead.
func externalImage(service, reference string) (protocol.DeployImage, error) {
	ref, err := oci.ParseReference(reference)
	if err != nil {
		return protocol.DeployImage{}, err
	}
	if ref.Digest == "" {
		return protocol.DeployImage{}, errors.New("an external image is pinned by digest")
	}
	host := strings.ReplaceAll(strings.ToLower(ref.Registry), ":", "-")
	return protocol.DeployImage{Service: service, Name: ref.Registry + "/" + ref.Repository, Ref: "localhost/" + host + "/" + ref.Repository,
		Reference: ref.Registry + "/" + ref.Repository + "@" + string(ref.Digest), External: true, Digest: string(ref.Digest)}, nil
}

// pinCompose returns the compose file text with each service of images given its image
// (images: compose service → image reference with digest). The rest of the file is kept
// as written (comments included). The file must have a services mapping holding every
// service named.
func pinCompose(text string, images map[string]string) (string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return "", fmt.Errorf("does not parse: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return "", errors.New("is not a compose file (a mapping with services)")
	}
	services := mappingValue(doc.Content[0], "services")
	if services == nil || services.Kind != yaml.MappingNode {
		return "", errors.New("has no services mapping")
	}
	for _, svc := range slices.Sorted(maps.Keys(images)) {
		node := mappingValue(services, svc)
		switch {
		case node == nil:
			return "", fmt.Errorf("has no service %q", svc)
		case node.Kind != yaml.MappingNode:
			return "", fmt.Errorf("service %q is not a mapping (write it out instead of an alias)", svc)
		}
		if v := mappingValue(node, "image"); v != nil {
			*v = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: images[svc]}
			continue
		}
		node.Content = append(node.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "image"},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: images[svc]})
	}
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return b.String(), nil
}

// mappingValue is the value of key in a mapping node (nil when it has none).
func mappingValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if k := m.Content[i]; k.Kind == yaml.ScalarNode && k.Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}
