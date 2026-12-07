package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/hubapi"
)

// manifestRepos is deploy.ManifestRepos (docs/design/gitops.md): where the hub clones
// and pushes a gitops environment's manifests repo. A repo Syre hosts is cloned from its
// bare repository and pushed through the git host (locked, recorded and published like
// any push); a repo with an external remote, or an external URL, over HTTPS with the
// forge token the hub stores for its host (as ref polling reads it), never on git's
// command line.
type manifestRepos struct {
	h *Hub
	// git is the git host (set once it is built, after the deploy domain).
	git *githost.Service
}

// remoteFor is the URL a manifests repo is read and written at, and whether Syre hosts
// it (then repoID is the hosted repo).
func (m *manifestRepos) remoteFor(ctx context.Context, g deploy.GitOps) (url string, hosted bool, err error) {
	if g.RepoID == "" {
		return g.URL, false, nil
	}
	r, err := m.h.store.GetRepo(ctx, g.RepoID)
	if err != nil {
		return "", false, fmt.Errorf("the manifests repo %s: %w", g.Repo, err)
	}
	if r.Hosted() {
		return "", true, nil
	}
	if strings.TrimSpace(r.RemoteURL) == "" {
		return "", false, fmt.Errorf("%w: the manifests repo %s has no remote", deploy.ErrInvalid, r.Name)
	}
	return r.RemoteURL, false, nil
}

func (m *manifestRepos) Clone(ctx context.Context, _ string, g deploy.GitOps, dir string) error {
	url, hosted, err := m.remoteFor(ctx, g)
	if err != nil {
		return err
	}
	if hosted {
		if m.git == nil {
			return errors.New("the hub's git host is not ready")
		}
		return m.git.Clone(ctx, g.RepoID, g.Branch, dir)
	}
	_, err = runHubGit(ctx, "", coreRemotes{m.h}.GitEnv(ctx, url), "clone", "--quiet", "--depth", "50", "--branch", g.Branch, "--single-branch", "--", url, dir)
	return err
}

func (m *manifestRepos) Push(ctx context.Context, _ string, g deploy.GitOps, dir, by string) error {
	url, hosted, err := m.remoteFor(ctx, g)
	if err != nil {
		return err
	}
	if hosted {
		if m.git == nil {
			return errors.New("the hub's git host is not ready")
		}
		err := m.git.PushFrom(ctx, g.RepoID, dir, g.Branch, hubapi.Principal{Kind: hubapi.PrincipalPerson, Name: "syre (gitops deploy approved by " + by + ")"})
		if errors.Is(err, githost.ErrConflict) {
			return fmt.Errorf("%w: %w", deploy.ErrConflict, err)
		}
		return err
	}
	_, err = runHubGit(ctx, dir, coreRemotes{m.h}.GitEnv(ctx, url), "push", "--quiet", "--porcelain", url, "HEAD:refs/heads/"+g.Branch)
	if err != nil && (strings.Contains(err.Error(), "[rejected]") || strings.Contains(err.Error(), "non-fast-forward") || strings.Contains(err.Error(), "fetch first")) {
		return fmt.Errorf("%w: %s moved on: %w", deploy.ErrConflict, g.Branch, err)
	}
	return err
}

// runHubGit runs git on the hub (in dir, "" none) with env added, non-interactively, for
// at most two minutes; without a stored token, git uses the hub machine's own credential
// helpers. Its error carries git's stderr, which holds no credential (the
// token is in a header in env, not in the URL).
func runHubGit(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	name := args[0]
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := executil.CommandContext(ctx, "git", args...)
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String() + stderr.String()), nil
}
