package review

import (
	"context"

	"github.com/BryanSant/syre/internal/events"
)

// RepoCI is the CI of one repo's head of the change: Syre's pipeline run at it (when one
// ran) and the forge's checks of it (an external remote's).
type RepoCI struct {
	RepoID   string      `json:"repo_id"`
	Repo     string      `json:"repo"`
	Branch   string      `json:"branch,omitempty"`
	Head     string      `json:"head"`
	Pipeline *PipelineCI `json:"pipeline,omitempty"`
	External *ExternalCI `json:"external,omitempty"`
	// Error says what could not be read.
	Error string `json:"error,omitempty"`
}

// CIView is the CI of a review's heads.
type CIView struct {
	Repos []RepoCI `json:"repos"`
}

// CI is the CI of the heads of a task's change (each repo's HEAD at the latest turn).
func (s *Service) CI(ctx context.Context, task string) (CIView, error) {
	sub, err := s.subject(ctx, SubjectRef{Task: task})
	if err != nil {
		return CIView{}, err
	}
	out := CIView{Repos: []RepoCI{}}
	cs, _, err := s.changes(ctx, sub)
	if err != nil {
		return CIView{}, err
	}
	branch := map[string]string{}
	for _, r := range sub.Repos {
		branch[r.RepoID] = r.Branch
	}
	for _, c := range cs {
		rc := RepoCI{RepoID: c.RepoID, Repo: c.Repo, Branch: branch[c.RepoID], Head: c.EndHead}
		if s.ci != nil && rc.Head != "" {
			if p, err := s.ci.PipelineRun(ctx, c.RepoID, rc.Branch, rc.Head); err != nil {
				rc.Error = "pipeline: " + err.Error()
			} else {
				rc.Pipeline = p
			}
			if x, err := s.ci.External(ctx, c.RepoID, rc.Head); err != nil {
				if rc.Error != "" {
					rc.Error += "; "
				}
				rc.Error += "external CI: " + err.Error()
			} else {
				rc.External = x
			}
		}
		out.Repos = append(out.Repos, rc)
	}
	return out, nil
}

// --- subscribers ------------------------------------------------------------------------

// OnProjectDeleted forgets a deleted project's reviews (idempotent: what is left goes).
func (s *Service) OnProjectDeleted(ctx context.Context, _ events.Meta, ev events.ProjectDeleted) error {
	return s.store.DeleteProject(ctx, ev.ProjectID)
}

// OnRepoDeleted forgets a deleted repo's comments and seen files.
func (s *Service) OnRepoDeleted(ctx context.Context, _ events.Meta, ev events.RepoDeleted) error {
	return s.store.DeleteRepo(ctx, ev.RepoID)
}
