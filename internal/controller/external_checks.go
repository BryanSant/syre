package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/store"
)

// External CI: a commit's checks as the repo's forge reports them (GitHub check runs and
// statuses, GitLab pipelines, Forgejo statuses, Bitbucket build statuses). The release
// gate reads them through deploy.ExternalChecks (forgeChecks); people read them with
// GET /api/projects/{id}/repos/{repo}/commits/{sha}/checks (a pipeline run's or a
// release's commit).

// commitChecks asks repoID's forge for commit sha's checks.
func (h *Hub) commitChecks(ctx context.Context, repoID, sha string) (forge.CommitStatus, error) {
	repo, err := h.store.GetRepo(ctx, repoID)
	if err != nil {
		return forge.CommitStatus{}, err
	}
	if repo.Hosted() || strings.TrimSpace(repo.RemoteURL) == "" {
		return forge.CommitStatus{}, fmt.Errorf("repo %s has no external remote, so no external CI", repo.Name)
	}
	fRepo, client, err := h.resolveForgeClient(ctx, repo.RemoteURL)
	if err != nil {
		return forge.CommitStatus{}, fmt.Errorf("the forge of %s: %w", repo.Name, err)
	}
	return client.CommitChecks(ctx, fRepo, sha)
}

// forgeChecks is deploy.ExternalChecks over the repos' forges.
type forgeChecks struct{ h *Hub }

func (f forgeChecks) CommitChecks(ctx context.Context, repoID, sha string) (deploy.ExternalCheck, error) {
	st, err := f.h.commitChecks(ctx, repoID, sha)
	if err != nil {
		return deploy.ExternalCheck{}, err
	}
	return externalCheck(st), nil
}

// externalCheck is a commit's checks as the release gate records them.
func externalCheck(st forge.CommitStatus) deploy.ExternalCheck {
	var running, failed []string
	out := deploy.ExternalCheck{}
	for _, c := range st.Checks {
		switch c.State {
		case forge.ChecksPending:
			running = append(running, c.Name)
			if out.URL == "" {
				out.URL = c.URL
			}
		case forge.ChecksFailed:
			failed = append(failed, c.Name)
		case forge.ChecksPassed, forge.ChecksNone:
		}
	}
	switch st.State {
	case forge.ChecksNone:
		out = deploy.ExternalCheck{State: deploy.ExternalNone}
	case forge.ChecksPending:
		out.State, out.Summary = deploy.ExternalPending, fmt.Sprintf("%d of %d checks running: %s", len(running), len(st.Checks), names(running))
	case forge.ChecksPassed:
		out = deploy.ExternalCheck{State: deploy.ExternalPassed, Summary: fmt.Sprintf("%d checks passed", len(st.Checks))}
	case forge.ChecksFailed:
		out = deploy.ExternalCheck{State: deploy.ExternalFailed, Summary: "failed: " + names(failed)}
		for _, c := range st.Checks {
			if c.State == forge.ChecksFailed {
				out.URL = c.URL
				break
			}
		}
		if f := st.Failure; f != nil {
			out.URL, out.Digest = f.URL, f.Digest.Text()
		}
	}
	return out
}

// names lists at most four names.
func names(list []string) string {
	if len(list) > 4 {
		return strings.Join(list[:4], ", ") + fmt.Sprintf(" and %d more", len(list)-4)
	}
	return strings.Join(list, ", ")
}

// commitChecksView is GET .../commits/{sha}/checks: the checks, and a failed job's digest
// as text.
type commitChecksView struct {
	forge.CommitStatus
	DigestText string `json:"digest_text,omitempty"`
}

// handleCommitChecks serves GET /api/projects/{id}/repos/{repo}/commits/{sha}/checks.
func (s *Server) handleCommitChecks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	proj, err := s.hub.resolveProject(ctx, r.PathValue("id"))
	if err != nil {
		writeWorkError(w, err)
		return
	}
	repo, err := resolveRepoIn(ctx, s.store, proj.ID, r.PathValue("repo"))
	if err != nil {
		writeWorkError(w, err)
		return
	}
	sha := strings.TrimSpace(r.PathValue("sha"))
	if len(sha) < 7 || strings.Trim(strings.ToLower(sha), "0123456789abcdef") != "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "sha must be a commit id"})
		return
	}
	st, err := s.hub.commitChecks(ctx, repo.ID, sha)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeWorkError(w, err)
		return
	case err != nil:
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	view := commitChecksView{CommitStatus: st}
	if st.Failure != nil {
		view.DigestText = st.Failure.Digest.Text()
	}
	hubapi.WriteJSON(w, http.StatusOK, view)
}
