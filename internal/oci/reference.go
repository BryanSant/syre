package oci

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/BryanSant/syre/internal/blob"
)

// The names the OCI Distribution spec allows.
var (
	repositoryRE = regexp.MustCompile(`^[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*)*$`)
	tagRE        = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)
)

// MaxRepositoryLength bounds a repository name (with its registry host, as Docker does).
const MaxRepositoryLength = 255

// ErrInvalidReference: not a reference, repository name or tag the spec allows.
var ErrInvalidReference = errors.New("invalid reference")

// ValidRepository checks a repository name ("factory/api"): lower-case components
// separated by "/", as the spec's grammar has them.
func ValidRepository(name string) error {
	if len(name) > MaxRepositoryLength || !repositoryRE.MatchString(name) {
		return fmt.Errorf("%w: repository name %q (lower-case letters, digits and separators . _ __ -, components joined by /)", ErrInvalidReference, name)
	}
	return nil
}

// ValidTag checks a tag: up to 128 letters, digits, _ . -, not starting with . or -.
func ValidTag(tag string) error {
	if !tagRE.MatchString(tag) {
		return fmt.Errorf("%w: tag %q", ErrInvalidReference, tag)
	}
	return nil
}

// Reference names a manifest in a registry: registry/repository[:tag][@digest]. With
// a digest the tag is informational (the digest is what is fetched).
type Reference struct {
	// Registry is the registry's host[:port] ("hub.example:8420", "ghcr.io").
	Registry   string
	Repository string
	Tag        string
	Digest     blob.Digest
}

// ParseReference reads "host[:port]/name[:tag][@sha256:…]". The registry is required:
// Syre never assumes Docker Hub. A reference with neither tag nor digest means the tag
// "latest".
func ParseReference(s string) (Reference, error) {
	var r Reference
	rest := s
	if at := strings.LastIndexByte(rest, '@'); at >= 0 {
		d, err := blob.ParseDigest(rest[at+1:])
		if err != nil {
			return Reference{}, fmt.Errorf("%w: %q: %w", ErrInvalidReference, s, err)
		}
		r.Digest, rest = d, rest[:at]
	}
	host, path, ok := strings.Cut(rest, "/")
	if !ok || host == "" || !(strings.ContainsAny(host, ".:") || host == "localhost") {
		return Reference{}, fmt.Errorf("%w: %q names no registry host (host[:port]/name[:tag])", ErrInvalidReference, s)
	}
	r.Registry = host
	if c := strings.LastIndexByte(path, ':'); c >= 0 {
		r.Tag, path = path[c+1:], path[:c]
		if err := ValidTag(r.Tag); err != nil {
			return Reference{}, err
		}
	}
	if err := ValidRepository(path); err != nil {
		return Reference{}, err
	}
	r.Repository = path
	if r.Tag == "" && r.Digest == "" {
		r.Tag = "latest"
	}
	return r, nil
}

// Ref is what the manifests endpoint takes: the digest when there is one, else the tag.
func (r Reference) Ref() string {
	if r.Digest != "" {
		return string(r.Digest)
	}
	return r.Tag
}

func (r Reference) String() string {
	s := r.Registry + "/" + r.Repository
	if r.Tag != "" {
		s += ":" + r.Tag
	}
	if r.Digest != "" {
		s += "@" + string(r.Digest)
	}
	return s
}

// WithDigest is r pinned to d (its tag kept for reading).
func (r Reference) WithDigest(d blob.Digest) Reference {
	r.Digest = d
	return r
}
