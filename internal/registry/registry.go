// Package registry is the hub's OCI registry (docs/design/registry.md; plan decision 7:
// the registry is the hub's own implementation over one blob store). It serves the OCI
// Distribution Specification v1.1 at /v2/ on the hub's listener (registryhttp), keeping
// every layer, config and manifest in the hub's blob store (internal/blob) and its own
// record of repositories, tags, manifests, the blobs each repository holds and uploads
// in progress (registrysql).
//
// A repository is named "<project>/<path>": the first component is a Syre project (its
// key, a lower-case slug of its name, or its sid), the rest any path the spec allows.
// Pushing to a repository of a project creates it. Who may pull, push and delete is the
// domain's decision (Authorize) for the hubapi.Principal the hub authenticated.
//
// What the registry still needs of the blob store it names as a blob.Referrer; its
// retention step (Compact) forgets what nothing needs any more (untagged manifests past
// a grace period, blobs a repository holds that no manifest uses, expired uploads), and
// the blob domain's collector deletes the bytes nothing names.
package registry

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/oci"
)

// ErrorCode is an error code of the OCI Distribution spec.
type ErrorCode string

// The spec's error codes.
const (
	CodeBlobUnknown         ErrorCode = "BLOB_UNKNOWN"
	CodeBlobUploadInvalid   ErrorCode = "BLOB_UPLOAD_INVALID"
	CodeBlobUploadUnknown   ErrorCode = "BLOB_UPLOAD_UNKNOWN"
	CodeDigestInvalid       ErrorCode = "DIGEST_INVALID"
	CodeManifestBlobUnknown ErrorCode = "MANIFEST_BLOB_UNKNOWN"
	CodeManifestInvalid     ErrorCode = "MANIFEST_INVALID"
	CodeManifestUnknown     ErrorCode = "MANIFEST_UNKNOWN"
	CodeNameInvalid         ErrorCode = "NAME_INVALID"
	CodeNameUnknown         ErrorCode = "NAME_UNKNOWN"
	CodeSizeInvalid         ErrorCode = "SIZE_INVALID"
	CodeUnauthorized        ErrorCode = "UNAUTHORIZED"
	CodeDenied              ErrorCode = "DENIED"
	CodeUnsupported         ErrorCode = "UNSUPPORTED"
	CodeTooManyRequests     ErrorCode = "TOOMANYREQUESTS"
)

// Error is a registry error with the spec's code; the HTTP handler answers it with the
// code's status and the spec's JSON error body.
type Error struct {
	Code    ErrorCode
	Message string
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

func errorf(code ErrorCode, format string, args ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

var (
	// ErrNotFound: no such repository, manifest, tag or upload (the REST handler's 404;
	// the protocol answers carry a spec code too).
	ErrNotFound = hubapi.NewError(hubapi.NotFound, "not found")
	// ErrOutOfOrder: a chunk that does not start where the upload is (HTTP 416).
	ErrOutOfOrder = errors.New("the chunk does not start where the upload is")
	// ErrTooLarge: more bytes than the blob store takes (HTTP 413).
	ErrTooLarge = errors.New("larger than the hub's blob store accepts")
	// ErrForbidden: a known principal that may not do this (HTTP 403, DENIED).
	ErrForbidden = errors.New("forbidden")
)

// notFound is a spec error that also matches ErrNotFound.
func notFound(code ErrorCode, format string, args ...any) error {
	return fmt.Errorf("%w%w", &Error{Code: code, Message: fmt.Sprintf(format, args...)}, nfMark{})
}

// nfMark makes an error match ErrNotFound without changing its message.
type nfMark struct{}

func (nfMark) Error() string        { return "" }
func (nfMark) Is(target error) bool { return target == ErrNotFound }

// Action is what a request does to a repository.
type Action string

const (
	// Pull reads manifests, blobs, tags, referrers and the catalog.
	Pull Action = "pull"
	// Push uploads blobs and manifests (and creates the repository).
	Push Action = "push"
	// Delete deletes tags, manifests and the blobs a repository holds.
	Delete Action = "delete"
)

// Authorize decides whether p may do a to a repository. Every authenticated principal
// pulls (there are no per-project grants: every person sees every project); people and
// machines push and delete; an MCP credential only pulls (the Orchestrator's credential
// is not a way to ship an image around Review).
func Authorize(p hubapi.Principal, a Action) error {
	switch p.Kind {
	case hubapi.PrincipalPerson, hubapi.PrincipalMachine:
		return nil
	case hubapi.PrincipalMCP:
		switch a {
		case Pull:
			return nil
		case Push, Delete:
			return fmt.Errorf("%w: an MCP credential may pull, not %s", ErrForbidden, a)
		}
	}
	return fmt.Errorf("%w: unknown principal", hubapi.ErrUnauthorized)
}

// Project is a project as the registry names it.
type Project struct {
	ID   string
	SID  string
	Name string
}

// Projects is what the registry needs of the legacy core's projects.
type Projects interface {
	// Projects lists every project.
	Projects(ctx context.Context) ([]Project, error)
}

// Keeper protects blobs from the blob collector while the registry is about to name
// them (blob.Service.Keep): a blob it was told of is not deleted for blob.Grace.
type Keeper interface {
	Keep(d blob.Digest)
}

// Grace is how long the registry keeps what nothing needs yet: an untagged manifest (a
// push in progress: an index's images come before it, a manifest before its tag) and a
// blob a repository holds that no manifest uses (an upload before its manifest).
const Grace = 24 * time.Hour

// UploadExpiry is how long an upload may sit with no request before it is dropped.
const UploadExpiry = 24 * time.Hour

// ProjectKeys are how each of all is named in repository names, by project id: its name
// in lower case with every run of other characters than letters and digits made one "-",
// unless that is empty or another project's too; then its sid.
func ProjectKeys(all []Project) map[string]string {
	slugs := make([]string, len(all))
	count := make(map[string]int, len(all))
	for i, p := range all {
		slugs[i] = slug(p.Name)
		count[slugs[i]]++
	}
	keys := make(map[string]string, len(all))
	for i, p := range all {
		k := slugs[i]
		if k == "" || count[k] > 1 || oci.ValidRepository(k) != nil {
			k = p.SID
		}
		keys[p.ID] = k
	}
	return keys
}

func slug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			b.WriteRune(r)
			dash = false
			continue
		}
		dash = true
	}
	return b.String()
}

// Name is a repository's full name: "<project key>/<path>".
func Name(projectKey, path string) string { return projectKey + "/" + path }

// splitName validates a repository name and splits it into the project segment and
// the path in the project.
func splitName(name string) (string, string, error) {
	if err := oci.ValidRepository(name); err != nil {
		return "", "", errorf(CodeNameInvalid, "%v", err)
	}
	project, path, ok := strings.Cut(name, "/")
	if !ok {
		return "", "", errorf(CodeNameInvalid, "a repository is named <project>/<name>, as %q is not", name)
	}
	return project, path, nil
}

// RefKind is what a manifest refers to.
type RefKind string

const (
	// RefBlob: a config or a layer.
	RefBlob RefKind = "blob"
	// RefManifest: a manifest of an index.
	RefManifest RefKind = "manifest"
)
