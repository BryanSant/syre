// Package oci is Syre's one OCI client (docs/design/registry.md, "The client"; plan
// section 4 item 3): the image formats (manifests, indexes, descriptors), the OCI image
// layout and the archives container runtimes save (oci-archive, docker-archive), and a
// client of the OCI Distribution API that pushes and pulls them to and from any
// registry: the hub's own, and later GHCR, Docker Hub, ECR or GAR through a credential
// source per host. It depends on no container runtime binary and on nothing of the hub,
// so syred links it too. The hub's registry (internal/registry) uses the same types to
// read what clients push.
package oci

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
)

// Media types Syre reads and writes. A registry stores any manifest of the four
// manifest types; layers and configs may be of any type.
const (
	MediaTypeImageManifest = "application/vnd.oci.image.manifest.v1+json"
	MediaTypeImageIndex    = "application/vnd.oci.image.index.v1+json"
	MediaTypeImageConfig   = "application/vnd.oci.image.config.v1+json"
	MediaTypeImageLayer    = "application/vnd.oci.image.layer.v1.tar"
	MediaTypeImageLayerGz  = "application/vnd.oci.image.layer.v1.tar+gzip"
	MediaTypeEmptyJSON     = "application/vnd.oci.empty.v1+json"

	MediaTypeDockerManifest     = "application/vnd.docker.distribution.manifest.v2+json"
	MediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	MediaTypeDockerConfig       = "application/vnd.docker.container.image.v1+json"
	MediaTypeDockerLayer        = "application/vnd.docker.image.rootfs.diff.tar.gzip"
	MediaTypeDockerForeignLayer = "application/vnd.docker.image.rootfs.foreign.diff.tar.gzip"

	// mediaTypeNondistributable is the prefix of OCI layers a registry need not hold.
	mediaTypeNondistributable = "application/vnd.oci.image.layer.nondistributable."
)

// ManifestMediaTypes are the manifest types a registry accepts and a client asks for.
var ManifestMediaTypes = []string{MediaTypeImageManifest, MediaTypeImageIndex, MediaTypeDockerManifest, MediaTypeDockerManifestList}

// AnnotationRefName names a manifest in an image layout's index.json (a tag, or a full
// reference as podman and docker write it).
const AnnotationRefName = "org.opencontainers.image.ref.name"

var (
	// ErrInvalidDigest: not "sha256:" and 64 lower-case hex characters.
	ErrInvalidDigest = errors.New("a digest is sha256: and 64 lower-case hex characters")
	// ErrDigestMismatch: the bytes do not hash to their digest, or are not their size.
	ErrDigestMismatch = errors.New("the content does not match its digest")
	// ErrInvalidManifest: not a manifest or index of a type Syre knows, or not JSON.
	ErrInvalidManifest = errors.New("invalid manifest")
	// ErrNotFound: the registry, layout or archive has no such content.
	ErrNotFound = errors.New("not found")
)

// Digest names content: "sha256:<64 lower-case hex>". Syre's registry and client hash
// with SHA-256 only.
type Digest string

const digestPrefix = "sha256:"

// ParseDigest checks s is a digest.
func ParseDigest(s string) (Digest, error) {
	h, ok := strings.CutPrefix(s, digestPrefix)
	if !ok || len(h) != sha256.Size*2 {
		return "", fmt.Errorf("%w: %q", ErrInvalidDigest, s)
	}
	for i := 0; i < len(h); i++ {
		if c := h[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return "", fmt.Errorf("%w: %q", ErrInvalidDigest, s)
		}
	}
	return Digest(s), nil
}

// Hex is the digest's hex part.
func (d Digest) Hex() string { return strings.TrimPrefix(string(d), digestPrefix) }

func (d Digest) String() string { return string(d) }

// DigestOf is the digest of b.
func DigestOf(b []byte) Digest {
	sum := sha256.Sum256(b)
	return Digest(digestPrefix + hex.EncodeToString(sum[:]))
}

// Verifier hashes what is written to it, to check content against its descriptor.
type Verifier struct {
	h hash.Hash
	n int64
}

// NewVerifier returns an empty Verifier.
func NewVerifier() *Verifier { return &Verifier{h: sha256.New()} }

func (v *Verifier) Write(p []byte) (int, error) {
	n, err := v.h.Write(p)
	v.n += int64(n)
	return n, err
}

// Digest is the digest of what was written.
func (v *Verifier) Digest() Digest { return Digest(digestPrefix + hex.EncodeToString(v.h.Sum(nil))) }

// Size is how many bytes were written.
func (v *Verifier) Size() int64 { return v.n }

// Check reports ErrDigestMismatch unless what was written is d's content (size < 0: any
// size).
func (v *Verifier) Check(d Digest, size int64) error {
	if size >= 0 && v.n != size {
		return fmt.Errorf("%w: %s is %d bytes, not %d", ErrDigestMismatch, d, v.n, size)
	}
	if got := v.Digest(); got != d {
		return fmt.Errorf("%w: expected %s, got %s", ErrDigestMismatch, d, got)
	}
	return nil
}

// Platform is what an image of an index runs on.
type Platform struct {
	Architecture string   `json:"architecture"`
	OS           string   `json:"os"`
	OSVersion    string   `json:"os.version,omitempty"`
	OSFeatures   []string `json:"os.features,omitempty"`
	Variant      string   `json:"variant,omitempty"`
}

func (p Platform) String() string {
	s := p.OS + "/" + p.Architecture
	if p.Variant != "" {
		s += "/" + p.Variant
	}
	return s
}

// Descriptor points at content by digest.
type Descriptor struct {
	MediaType    string            `json:"mediaType"`
	Digest       Digest            `json:"digest"`
	Size         int64             `json:"size"`
	URLs         []string          `json:"urls,omitempty"`
	Annotations  map[string]string `json:"annotations,omitempty"`
	ArtifactType string            `json:"artifactType,omitempty"`
	Platform     *Platform         `json:"platform,omitempty"`
}

// Distributable reports whether a registry holds the content (a non-distributable or
// foreign layer is fetched from its URLs instead).
func (d Descriptor) Distributable() bool {
	return !strings.HasPrefix(d.MediaType, mediaTypeNondistributable) && d.MediaType != MediaTypeDockerForeignLayer
}

// Manifest is an image manifest (OCI, or Docker's v2 schema 2, which has the same
// shape).
type Manifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType,omitempty"`
	ArtifactType  string            `json:"artifactType,omitempty"`
	Config        Descriptor        `json:"config"`
	Layers        []Descriptor      `json:"layers"`
	Subject       *Descriptor       `json:"subject,omitempty"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

// Index is an image index (OCI, or Docker's manifest list, which has the same shape),
// and an image layout's index.json.
type Index struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType,omitempty"`
	ArtifactType  string            `json:"artifactType,omitempty"`
	Manifests     []Descriptor      `json:"manifests"`
	Subject       *Descriptor       `json:"subject,omitempty"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

// ManifestKind is what a manifest's media type makes it.
type ManifestKind string

const (
	// KindImage: an image manifest (config and layers).
	KindImage ManifestKind = "image"
	// KindIndex: an index of other manifests.
	KindIndex ManifestKind = "index"
)

// KindOf is the kind of a manifest media type (false for a type that is not one).
func KindOf(mediaType string) (ManifestKind, bool) {
	switch mediaType {
	case MediaTypeImageManifest, MediaTypeDockerManifest:
		return KindImage, true
	case MediaTypeImageIndex, MediaTypeDockerManifestList:
		return KindIndex, true
	}
	return "", false
}

// Parsed is what a manifest names: the blobs a registry must hold for it (an image's
// config and layers), the manifests it lists (an index's), the manifest it refers to
// (its subject), and how a referrers list shows it.
type Parsed struct {
	MediaType string
	Kind      ManifestKind
	Digest    Digest
	Size      int64
	// Blobs are the config and the distributable layers of an image manifest.
	Blobs []Descriptor
	// Manifests are the manifests of an index.
	Manifests []Descriptor
	Subject   *Descriptor
	// ArtifactType is the manifest's artifactType, else (an image manifest) its
	// config's media type.
	ArtifactType string
	Annotations  map[string]string
}

// ParseManifest reads a manifest or index. contentType is the media type it was sent or
// stored with ("": the body's own mediaType field). A body that names a media type of
// its own must agree with contentType.
func ParseManifest(contentType string, body []byte) (Parsed, error) {
	var head struct {
		SchemaVersion int    `json:"schemaVersion"`
		MediaType     string `json:"mediaType"`
	}
	if err := json.Unmarshal(body, &head); err != nil {
		return Parsed{}, fmt.Errorf("%w: %w", ErrInvalidManifest, err)
	}
	mt := contentType
	if i := strings.IndexByte(mt, ';'); i >= 0 {
		mt = strings.TrimSpace(mt[:i])
	}
	if mt == "" {
		mt = head.MediaType
	}
	if head.MediaType != "" && head.MediaType != mt {
		return Parsed{}, fmt.Errorf("%w: the body's mediaType %q is not %q", ErrInvalidManifest, head.MediaType, mt)
	}
	kind, ok := KindOf(mt)
	if !ok {
		return Parsed{}, fmt.Errorf("%w: unsupported media type %q", ErrInvalidManifest, mt)
	}
	if head.SchemaVersion != 2 {
		return Parsed{}, fmt.Errorf("%w: schemaVersion %d, not 2", ErrInvalidManifest, head.SchemaVersion)
	}
	out := Parsed{MediaType: mt, Kind: kind, Digest: DigestOf(body), Size: int64(len(body))}
	check := func(d Descriptor, what string) error {
		if _, err := ParseDigest(string(d.Digest)); err != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidManifest, what, err)
		}
		if d.Size < 0 {
			return fmt.Errorf("%w: %s has a negative size", ErrInvalidManifest, what)
		}
		return nil
	}
	switch kind {
	case KindImage:
		var m Manifest
		if err := json.Unmarshal(body, &m); err != nil {
			return Parsed{}, fmt.Errorf("%w: %w", ErrInvalidManifest, err)
		}
		if err := check(m.Config, "config"); err != nil {
			return Parsed{}, err
		}
		out.Blobs = append(out.Blobs, m.Config)
		for i, l := range m.Layers {
			if err := check(l, fmt.Sprintf("layer %d", i)); err != nil {
				return Parsed{}, err
			}
			if l.Distributable() {
				out.Blobs = append(out.Blobs, l)
			}
		}
		out.Subject, out.Annotations = m.Subject, m.Annotations
		out.ArtifactType = m.ArtifactType
		if out.ArtifactType == "" {
			out.ArtifactType = m.Config.MediaType
		}
	case KindIndex:
		var x Index
		if err := json.Unmarshal(body, &x); err != nil {
			return Parsed{}, fmt.Errorf("%w: %w", ErrInvalidManifest, err)
		}
		for i, d := range x.Manifests {
			if err := check(d, fmt.Sprintf("manifest %d", i)); err != nil {
				return Parsed{}, err
			}
		}
		out.Manifests = x.Manifests
		out.Subject, out.Annotations, out.ArtifactType = x.Subject, x.Annotations, x.ArtifactType
	}
	if out.Subject != nil {
		if err := check(*out.Subject, "subject"); err != nil {
			return Parsed{}, err
		}
	}
	return out, nil
}

// readAllMax reads r to its end, failing when it holds more than max bytes.
func readAllMax(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("more than %d bytes", max)
	}
	return b, nil
}

// MaxManifestSize is the largest manifest Syre reads or a registry of it accepts.
const MaxManifestSize = 4 << 20
