package pipeline

import (
	"context"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// RunView is a run as the REST API, the web app and fleet updates show it: the run with
// its repo's and machine's names, its digest as text, and a passed run's artifacts.
type RunView struct {
	Run
	Repo       string `json:"repo"`
	Machine    string `json:"machine,omitempty"`
	DigestText string `json:"digest_text,omitempty"`
	// Artifacts are a passed run's artifacts, by name (GET /api/blobs/{digest} serves
	// each); Images its container images, by name (in the hub's registry).
	Artifacts []Artifact `json:"artifacts,omitempty"`
	Images    []Image    `json:"images,omitempty"`
}

// View decorates run; tails false drops the steps' output tails (StepTail serves them).
func (s *Service) View(ctx context.Context, run Run, tails bool) RunView {
	v := RunView{Run: run}
	v.DigestJSON = ""
	if repo, err := s.repos.Repo(ctx, run.RepoID); err == nil {
		v.Repo = repo.Name
	}
	if run.WorkerID != "" {
		if m, ok := s.fleet.Machine(ctx, run.WorkerID); ok {
			v.Machine = m.Name
		}
	}
	if d := Digest(run); d != nil && run.State == protocol.PipelineFailed {
		v.DigestText = d.Text()
	}
	if run.State == protocol.PipelinePassed {
		if arts, err := s.store.ListArtifacts(ctx, ArtifactFilter{RunID: run.ID}); err == nil {
			slices.SortFunc(arts, func(a, b Artifact) int { return strings.Compare(a.Name, b.Name) })
			v.Artifacts = arts
		}
		if imgs, err := s.store.ListImages(ctx, ImageFilter{RunID: run.ID}); err == nil {
			slices.SortFunc(imgs, func(a, b Image) int { return strings.Compare(a.Name, b.Name) })
			for i := range imgs {
				imgs[i].Blobs = nil // what a view needs is the image, not its layers
			}
			v.Images = imgs
		}
	}
	if !tails && len(run.Steps) > 0 {
		v.Steps = slices.Clone(run.Steps)
		for i := range v.Steps {
			v.Steps[i].OutputTail = ""
		}
	}
	return v
}
