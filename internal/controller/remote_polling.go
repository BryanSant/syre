package controller

import (
	"context"
	"encoding/base64"
	"strings"

	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/githost"
)

// coreRemotes is githost.Remotes over the hub's repos and stored forge tokens: what the
// git host polls for pushes made outside Syre (githost/poll.go).
type coreRemotes struct{ h *Hub }

// RemoteRepos lists the repos with an external remote, each in its first project.
func (c coreRemotes) RemoteRepos(ctx context.Context) ([]githost.RemoteRepo, error) {
	repos, err := c.h.store.ListRepos(ctx, "")
	if err != nil {
		return nil, err
	}
	out := make([]githost.RemoteRepo, 0, len(repos))
	for _, r := range repos {
		if r.Hosted() || strings.TrimSpace(r.RemoteURL) == "" || len(r.ProjectIDs) == 0 {
			continue
		}
		out = append(out, githost.RemoteRepo{ID: r.ID, ProjectID: r.ProjectIDs[0], Name: r.Name, RemoteURL: r.RemoteURL,
			DefaultBranch: r.DefaultBranch})
	}
	return out, nil
}

// GitEnv gives git the token a person stored for an HTTPS remote's host, as an
// Authorization header in git's environment (never on its command line). Without one,
// git uses the hub machine's own credential helpers, non-interactively.
func (c coreRemotes) GitEnv(ctx context.Context, remoteURL string) []string {
	lower := strings.ToLower(strings.TrimSpace(remoteURL))
	if !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "http://") {
		return nil
	}
	host, _, _, err := forge.ParseRemoteURL(remoteURL)
	if err != nil {
		return nil
	}
	tokens, ok := c.h.forgeResolver().(interface {
		StoredToken(ctx context.Context, host string) (string, forge.Kind, bool)
	})
	if !ok {
		return nil
	}
	token, kind, found := tokens.StoredToken(ctx, host)
	if !found {
		return nil
	}
	cred := token
	if !strings.Contains(token, ":") {
		cred = forge.GitUser(kind) + ":" + token
	}
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(cred)),
	}
}
