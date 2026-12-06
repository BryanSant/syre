package store

import (
	"context"
	"time"
)

// Artifacts (docs/design/factory.md, "Blobs and artifacts"): the files a passed
// pipeline run's steps declared, each stored as a blob in the hub's blob store. A run's
// artifacts are recorded with its end (FinishPipelineRun), so a passed run never shows
// without them. An artifact is named by its file name, unique within a run; F3's deploy
// file names one (artifact = "api-linux-amd64") and finds it with FindArtifact.

// Artifact is one file a passed pipeline run produced.
type Artifact struct {
	ID        string `json:"id"`
	RunID     string `json:"run_id"`
	ProjectID string `json:"project_id"`
	RepoID    string `json:"repo_id"`
	// SHA is the commit the run built.
	SHA string `json:"sha"`
	// Step is the step that declared it; Name its file name; Path its repo path.
	Step string `json:"step"`
	Name string `json:"name"`
	Path string `json:"path"`
	// Digest names its blob ("sha256:…"); Size is in bytes.
	Digest    string    `json:"digest"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"created_at"`
}

// ArtifactFilter selects artifacts (empty fields match any).
type ArtifactFilter struct {
	RunID  string
	RepoID string
	SHA    string
	Name   string
	Digest string
	Limit  int
}

// PipelineRunEnd is how a run ended: its final state, the commit, why (error), its
// digest (protocol.RunDigest JSON) and, for a passed run, its artifacts.
type PipelineRunEnd struct {
	ID         string
	State      string
	SHA        string
	Error      string
	DigestJSON string
	At         time.Time
	// Artifacts are recorded with the run's end (their ID, RunID, ProjectID, RepoID, SHA
	// and CreatedAt are filled from the run).
	Artifacts []Artifact
}

// ArtifactStore reads artifacts. They are written with their run's end
// (PipelineStore.FinishPipelineRun) and deleted by retention (CompactPipeline) or with
// their run, repo or project.
type ArtifactStore interface {
	// ListArtifacts returns artifacts, the newest run's first, then by name.
	ListArtifacts(ctx context.Context, f ArtifactFilter) ([]Artifact, error)
	// FindArtifact returns the artifact called name of the newest run of repoID at commit
	// sha that has one (ErrNotFound when none does).
	FindArtifact(ctx context.Context, repoID, sha, name string) (Artifact, error)
	// ArtifactDigests returns every digest an artifact names, once each.
	ArtifactDigests(ctx context.Context) ([]string, error)
}
