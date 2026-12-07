package registry

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/blob"
)

// Repository is one repository: a project's (by id) and its path in the project.
type Repository struct {
	ID        string    `json:"id"`
	ProjectID string    `json:"project_id"`
	Path      string    `json:"path"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Ref is a digest a manifest names: a blob (config, layer) or a manifest (an index's).
type Ref struct {
	Digest blob.Digest
	Size   int64
	Kind   RefKind
}

// Manifest is a manifest a repository holds (its bytes are a blob).
type Manifest struct {
	RepoID    string      `json:"-"`
	Digest    blob.Digest `json:"digest"`
	MediaType string      `json:"media_type"`
	Size      int64       `json:"size"`
	// ArtifactType is how a referrers list shows it (the manifest's artifactType, else
	// its config's media type).
	ArtifactType string `json:"artifact_type,omitempty"`
	// Subject is the manifest this one refers to ("" for none).
	Subject     blob.Digest       `json:"subject,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	CreatedAt   time.Time         `json:"created_at"`
	// Refs are what it names (set when it is put; not read back by GetManifest).
	Refs []Ref `json:"-"`
}

// Tag names a manifest of a repository.
type Tag struct {
	Name      string      `json:"name"`
	Digest    blob.Digest `json:"digest"`
	UpdatedAt time.Time   `json:"updated_at"`
}

// Upload is a blob upload in progress (its bytes are in the uploads directory).
type Upload struct {
	ID        string
	RepoID    string
	StartedAt time.Time
	UpdatedAt time.Time
}

// Link is a blob a repository holds: uploaded to it, mounted into it, or named by one
// of its manifests.
type Link struct {
	Digest   blob.Digest
	Size     int64
	LinkedAt time.Time
}

// Node is a manifest as the retention step sees it.
type Node struct {
	Digest    blob.Digest
	Subject   blob.Digest
	CreatedAt time.Time
	Tagged    bool
	// Children are the manifests it lists (an index).
	Children []blob.Digest
}

// Counts are the registry's size (Settings → Storage).
type Counts struct {
	Repositories int64 `json:"repositories"`
	Tags         int64 `json:"tags"`
	Manifests    int64 `json:"manifests"`
	// Blobs and Bytes count every distinct digest the registry names once.
	Blobs int64 `json:"blobs"`
	Bytes int64 `json:"bytes"`
}

// Store is the registry's record (registrysql). Errors wrap ErrNotFound for what does
// not exist.
type Store interface {
	// EnsureRepo returns the repository of project at path, creating it.
	EnsureRepo(ctx context.Context, projectID, path string, at time.Time) (Repository, error)
	GetRepo(ctx context.Context, projectID, path string) (Repository, error)
	GetRepoByID(ctx context.Context, id string) (Repository, error)
	// ListRepos lists repositories (a project's, or every one for ""), by project and path.
	ListRepos(ctx context.Context, projectID string) ([]Repository, error)
	// DeleteProject forgets every repository of a project.
	DeleteProject(ctx context.Context, projectID string) (int64, error)

	// LinkBlob records that a repository holds a blob (again: at is the new time).
	LinkBlob(ctx context.Context, repoID string, d blob.Digest, size int64, at time.Time) error
	GetLink(ctx context.Context, repoID string, d blob.Digest) (Link, error)
	UnlinkBlob(ctx context.Context, repoID string, d blob.Digest) error

	// PutManifest records a manifest and its refs (kept as they were when it exists),
	// links its blobs, and points tag at it ("" for none), in one transaction.
	PutManifest(ctx context.Context, m Manifest, tag string, at time.Time) error
	GetManifest(ctx context.Context, repoID string, d blob.Digest) (Manifest, error)
	// DeleteManifest deletes a manifest and every tag of it.
	DeleteManifest(ctx context.Context, repoID string, d blob.Digest) error
	// Referrers are the repository's manifests whose subject is d, oldest first.
	Referrers(ctx context.Context, repoID string, subject blob.Digest) ([]Manifest, error)
	// ManifestSizes are a repository's manifests' own sizes and what each names.
	ManifestRefs(ctx context.Context, repoID string, d blob.Digest) ([]Ref, error)

	GetTag(ctx context.Context, repoID, name string) (Tag, error)
	// ListTags lists a repository's tags after last (lexically), at most n (n < 0: all).
	ListTags(ctx context.Context, repoID, last string, n int) ([]Tag, error)
	DeleteTag(ctx context.Context, repoID, name string) error

	CreateUpload(ctx context.Context, u Upload) error
	GetUpload(ctx context.Context, id string) (Upload, error)
	TouchUpload(ctx context.Context, id string, at time.Time) error
	DeleteUpload(ctx context.Context, id string) error
	// ExpiredUploads are the uploads with no request since before.
	ExpiredUploads(ctx context.Context, before time.Time) ([]Upload, error)

	// Nodes are a repository's manifests for the retention step.
	Nodes(ctx context.Context, repoID string) ([]Node, error)
	// DeleteManifests deletes manifests of a repository (and their tags and refs).
	DeleteManifests(ctx context.Context, repoID string, ds []blob.Digest) (int64, error)
	// PruneLinks forgets the blobs a repository holds that none of its manifests names,
	// linked before before.
	PruneLinks(ctx context.Context, repoID string, before time.Time) (int64, error)
	// DeleteEmptyRepos deletes repositories with no manifest, blob or upload, last
	// changed before before.
	DeleteEmptyRepos(ctx context.Context, before time.Time) (int64, error)
	// Digests is every digest the registry names: manifests, what they name, linked blobs.
	Digests(ctx context.Context) ([]blob.Digest, error)
	Counts(ctx context.Context) (Counts, error)
}
