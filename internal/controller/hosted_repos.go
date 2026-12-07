package controller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/githost/githosthttp"
	"github.com/BryanSant/syre/internal/githost/githostssh"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Repos the hub hosts (internal/githost, docs/design/githost.md): the controller's side.
// A hosted repo has no remote URL of its own (store.RepoIdentityHosted). Wherever the
// hub hands a machine a repo's remote (checkout bindings, pipeline runs, delivery), a
// hosted repo's is the git host's path on the hub's address as that machine reaches
// it, worked out when the work is dispatched (hubBaseFor): a new hub address never
// orphans a hosted repo.

// coreHostedRepos is githost.Repos over the hub's projects and repos.
type coreHostedRepos struct{ h *Hub }

func githostErr(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return domainErr{err: err, kind: githost.ErrNotFound}
	}
	return err
}

func (c coreHostedRepos) coreRepo(ctx context.Context, r store.Repo) (githost.CoreRepo, error) {
	out := githost.CoreRepo{ID: r.ID, SID: r.SID, Name: r.Name, DefaultBranch: r.DefaultBranch, Hosted: r.Hosted()}
	for _, pid := range r.ProjectIDs {
		p, err := c.h.store.GetProject(ctx, pid)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return githost.CoreRepo{}, err
		}
		out.Projects = append(out.Projects, githost.Project{ID: p.ID, SID: p.SID, Name: p.Name})
	}
	return out, nil
}

func (c coreHostedRepos) Repo(ctx context.Context, id string) (githost.CoreRepo, error) {
	r, err := c.h.store.GetRepo(ctx, id)
	if err != nil {
		return githost.CoreRepo{}, githostErr(err)
	}
	return c.coreRepo(ctx, r)
}

func (c coreHostedRepos) Find(ctx context.Context, projectRef, repoRef string) (githost.CoreRepo, error) {
	p, err := c.h.resolveProject(ctx, projectRef)
	if err != nil {
		return githost.CoreRepo{}, githostErr(err)
	}
	r, err := resolveRepoIn(ctx, c.h.store, p.ID, repoRef)
	if err != nil {
		return githost.CoreRepo{}, githostErr(err)
	}
	if !r.HasProject(p.ID) {
		return githost.CoreRepo{}, fmt.Errorf("%w: repo %s is not in project %s", githost.ErrNotFound, repoRef, p.Name)
	}
	return c.coreRepo(ctx, r)
}

// machineGitCredentials is githost.Credentials: a machine the hub attaches to itself
// (its own, or over SSH) has no credential of its own, so it gets one minted for git
// each time it links, and the git credentials it was given before are revoked. A
// machine that joined with a code (or has any credential that is not one of these)
// already has its credential; a hub without authentication needs none.
type machineGitCredentials struct{ s *Server }

func (m machineGitCredentials) ForMachine(ctx context.Context, machineID string) (string, bool, error) {
	s := m.s
	if s.auth.NoAuth() {
		return "", false, nil
	}
	w, err := s.store.GetWorker(ctx, machineID)
	if err != nil {
		return "", false, err
	}
	if transportForWorker(w) == TransportOutbound {
		return "", false, nil
	}
	creds, err := s.store.ListMachineCredentials(ctx, machineID)
	if err != nil {
		return "", false, err
	}
	for _, c := range creds {
		if c.RevokedAt == nil && c.Source != store.MachineCredGit {
			// It has a credential of its own (it joined once): git uses that.
			return "", false, nil
		}
	}
	tok, cred, err := s.mintMachineCredential(ctx, machineID, store.MachineCredGit)
	if err != nil {
		return "", false, err
	}
	for _, c := range creds {
		if c.RevokedAt == nil && c.ID != cred.ID {
			if err := s.store.RevokeMachineCredential(ctx, c.ID, "replaced by the git credential of a new link", s.machines.clock()); err != nil {
				s.logger.Warn("revoke a machine's earlier git credential failed", "worker_id", machineID, "credential", c.SID, "err", err)
			}
		}
	}
	return tok, true, nil
}

// tokenAuth is hubapi.Authenticator over the hub's credentials, for the tools that are
// not the web app (git over smart HTTP, container registry clients): HTTP Basic (their
// credential helpers; the password is the token, the user name is ignored) or a bearer
// token. A machine credential is a machine; a device credential, the recovery key or a
// trusted Tailscale identity a person; an MCP credential an MCP principal (each domain
// lets it read only). A browser session never authenticates such a request.
type tokenAuth struct{ s *Server }

func (a tokenAuth) Principal(r *http.Request) (hubapi.Principal, error) {
	s := a.s
	if s.auth.NoAuth() {
		return hubapi.Principal{Kind: hubapi.PrincipalPerson, Name: "local"}, nil
	}
	tok := ""
	if user, pw, ok := r.BasicAuth(); ok {
		tok = strings.TrimSpace(pw)
		if tok == "" {
			tok = strings.TrimSpace(user) // https://<token>@hub/…
		}
	} else {
		tok = auth.BearerToken(r)
	}
	if tok == "" {
		return hubapi.Principal{}, hubapi.ErrUnauthorized
	}
	if _, _, isMachine := auth.ParseMachineCredential(tok); isMachine {
		b, ok := s.authenticateMachineToken(r.Context(), tok)
		if !ok || b.removed != nil || b.workerID == "" {
			return hubapi.Principal{}, hubapi.ErrUnauthorized
		}
		return hubapi.Principal{Kind: hubapi.PrincipalMachine, Name: s.workerSID(r.Context(), b.workerID), MachineID: b.workerID}, nil
	}
	// The token as a bearer, never the request's cookies.
	rr := r.Clone(r.Context())
	rr.Header = http.Header{"Authorization": {"Bearer " + tok}}
	if v := r.Header.Get("Tailscale-User-Login"); v != "" {
		rr.Header.Set("Tailscale-User-Login", v)
	}
	id, ok := s.auth.Authenticate(rr)
	if !ok {
		return hubapi.Principal{}, hubapi.ErrUnauthorized
	}
	if id.Device != nil && id.Device.Kind == store.DeviceKindMCP {
		return hubapi.Principal{Kind: hubapi.PrincipalMCP, Name: id.User}, nil
	}
	return hubapi.Principal{Kind: hubapi.PrincipalPerson, Name: id.User}, nil
}

// mountGitHost serves the hosted repos over smart HTTP under /git/.
func (s *Server) mountGitHost() {
	if s.hub.mods.githost == nil {
		return
	}
	s.mux.Handle(githosthttp.Prefix, githosthttp.New(s.hub.mods.githost, tokenAuth{s}, s.logger))
}

// coreGitMachines is githost.Machines over the hub's fleet: a machine by reference, and
// the machine whose transfer key (its fleet identity, from worker.hello) has a key's
// fingerprint. A removed machine's transfer key is deleted with it.
type coreGitMachines struct{ h *Hub }

func (c coreGitMachines) Machine(ctx context.Context, ref string) (fleet.Machine, error) {
	ref = strings.TrimSpace(ref)
	w, err := c.h.store.GetWorker(ctx, c.h.resolveMachine(ctx, ref))
	if err != nil {
		return fleet.Machine{}, fmt.Errorf("%w: no machine %s", githost.ErrNotFound, ref)
	}
	return fleet.Machine{ID: w.ID, Name: w.Name}, nil
}

func (c coreGitMachines) ByKey(ctx context.Context, fingerprint string) (fleet.Machine, bool, error) {
	keys, err := c.h.store.ListTransferKeys(ctx)
	if err != nil {
		return fleet.Machine{}, false, err
	}
	for _, k := range keys {
		if k.Fingerprint != fingerprint {
			continue
		}
		w, err := c.h.store.GetWorker(ctx, k.WorkerID)
		if errors.Is(err, store.ErrNotFound) {
			return fleet.Machine{}, false, nil
		}
		if err != nil {
			return fleet.Machine{}, false, err
		}
		if transportForWorker(w) == TransportOutbound {
			// A machine that joined with a code is in the fleet while one of its
			// credentials is: revoked ones sign nothing in, over HTTP or SSH.
			creds, err := c.h.store.ListMachineCredentials(ctx, w.ID)
			if err != nil {
				return fleet.Machine{}, false, err
			}
			active := false
			for _, cr := range creds {
				active = active || cr.RevokedAt == nil
			}
			if !active {
				return fleet.Machine{}, false, nil
			}
		}
		return fleet.Machine{ID: w.ID, Name: w.Name}, true, nil
	}
	return fleet.Machine{}, false, nil
}

// gitSSHAuth is githostssh.Authenticator: with --no-auth any key is the person "local"
// (as any HTTP request is); otherwise the git host decides (a machine's fleet key, a
// person's added key). There is no MCP principal over SSH.
type gitSSHAuth struct{ s *Server }

func (a gitSSHAuth) Principal(ctx context.Context, key ssh.PublicKey) (hubapi.Principal, error) {
	if a.s.auth.NoAuth() {
		return hubapi.Principal{Kind: hubapi.PrincipalPerson, Name: "local"}, nil
	}
	return a.s.hub.mods.githost.PrincipalForKey(ctx, ssh.FingerprintSHA256(key))
}

// ServeGitSSH serves the hosted repos over SSH on ln ([git] ssh_listen) until the server
// shuts down. The host key is made once, next to the database (githostssh.HostKeyFileName),
// and shown under Settings → Devices.
func (s *Server) ServeGitSSH(ln net.Listener) error {
	serving := false
	defer func() {
		if !serving {
			_ = ln.Close() // nothing serves it
		}
	}()
	gh := s.hub.mods.githost
	if gh == nil || gh.Dir() == "" {
		return errors.New("this hub hosts no repos")
	}
	s.cfgMu.RLock()
	db := s.cfg.DBPath
	s.cfgMu.RUnlock()
	if db == "" {
		return errors.New("the hub has no Syre home to keep its SSH host key in")
	}
	key, err := githostssh.LoadOrCreateHostKey(filepath.Join(filepath.Dir(db), githostssh.HostKeyFileName))
	if err != nil {
		return err
	}
	srv := githostssh.New(gh, gitSSHAuth{s}, key, githostssh.Options{Logger: s.logger, Track: func(start bool) {
		// The hub waits for git sessions (WaitIdle) before it closes its database.
		if start {
			s.inflight.add()
		} else {
			s.inflight.done()
		}
	}})
	s.gitSSHMu.Lock()
	if s.gitSSHClosed {
		s.gitSSHMu.Unlock()
		return nil
	}
	s.gitSSH = append(s.gitSSH, srv)
	s.gitSSHMu.Unlock()
	serving = true
	info := githostssh.Info(ln.Addr(), key)
	gh.SetSSH(info)
	s.logger.Info("Git over SSH on "+info.Listen, "host_key", info.Fingerprint)
	return srv.Serve(ln)
}

// GitSSH asks the hub about its git SSH server (GET /api/git/ssh): ok false when it
// serves none.
func (c *RemoteFleetClient) GitSSH(ctx context.Context) (githost.SSHInfo, bool, error) {
	var v struct {
		Enabled         bool `json:"enabled"`
		githost.SSHInfo `json:",inline"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/api/git/ssh", nil, &v); err != nil {
		return githost.SSHInfo{}, false, err
	}
	return v.SSHInfo, v.Enabled, nil
}

// closeGitSSH stops the SSH servers and waits for their sessions.
func (s *Server) closeGitSSH() {
	s.gitSSHMu.Lock()
	s.gitSSHClosed = true
	list := s.gitSSH
	s.gitSSH = nil
	s.gitSSHMu.Unlock()
	for _, srv := range list {
		_ = srv.Close() // never fails
	}
}

// hubBaseFor is the hub's base URL as machine workerID reaches it: the URL a machine that
// connects out dialed for its current link; for the hub's own machine its loopback
// address; for a machine it reaches over SSH its public URL, else its address on the
// network (an error when the hub listens on loopback only).
func (h *Hub) hubBaseFor(ctx context.Context, workerID string) (string, error) {
	if wc := h.workerConnFor(workerID); wc != nil && wc.hubBase != "" {
		return wc.hubBase, nil
	}
	listen := ""
	if h.listenAddr != nil {
		listen = h.listenAddr()
	}
	w, err := h.store.GetWorker(ctx, workerID)
	if err != nil {
		return "", err
	}
	if transportForWorker(w) == TransportLocal {
		return loopbackBase(listen), nil
	}
	if h.publicURL != "" {
		return strings.TrimRight(h.publicURL, "/"), nil
	}
	cands, _ := ReachableCandidates(listen, "", "")
	for _, c := range cands {
		if c.BaseURL != "" {
			return c.BaseURL, nil
		}
	}
	return "", fmt.Errorf("%s cannot reach the hub's git host: the hub listens on this machine only; turn on network access or set public_url", h.workerLabel(ctx, workerID))
}

// loopbackBase is the hub's URL on this machine for its listen address.
func loopbackBase(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" || port == "0" {
		host, port = "", "8420"
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if host == "" || strings.EqualFold(host, "localhost") || (ip != nil && (ip.IsUnspecified() || ip.IsLoopback())) {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(strings.Trim(host, "[]"), port)
}

// requestBase is the hub's base URL for a person (its public URL when set, else as the
// request reached it).
func (h *Hub) requestBase(r *http.Request) string {
	if h.publicURL != "" {
		return strings.TrimRight(h.publicURL, "/")
	}
	return dialedBase(r)
}

// dialedBase is the hub's base URL as a request reached it.
func dialedBase(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// hostedURL is a hosted repo's URL on base.
func (h *Hub) hostedURL(ctx context.Context, repoID, base string) (string, error) {
	if h.mods.githost == nil {
		return "", errors.New("this hub hosts no repos")
	}
	p, err := h.mods.githost.URLPath(ctx, repoID)
	if err != nil {
		return "", err
	}
	return base + p, nil
}

// hostedSSHURL is a hosted repo's SSH URL on base's host and the SSH server's port
// ("ssh://<host>:<port>/<project>/<repo>.git"; "" when the hub serves no SSH).
func (h *Hub) hostedSSHURL(ctx context.Context, repoID, base string) string {
	gh := h.mods.githost
	if gh == nil {
		return ""
	}
	info := gh.SSH()
	if info.Port == 0 {
		return ""
	}
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	p, err := gh.SSHPath(ctx, repoID)
	if err != nil {
		return ""
	}
	return "ssh://" + net.JoinHostPort(u.Hostname(), strconv.Itoa(info.Port)) + p
}

// repoRemote is the remote machine workerID uses for repo: the repo's remote URL, or a
// hosted repo's URL on the hub's address as that machine reaches it ("" when there is
// none; the reason is logged).
func (h *Hub) repoRemote(ctx context.Context, repo store.Repo, workerID string) string {
	if !repo.Hosted() {
		return repo.RemoteURL
	}
	u, err := h.repoRemoteErr(ctx, repo, workerID)
	if err != nil {
		h.logger.Warn("no URL of a hosted repo for a machine", "repo", repo.Name, "worker_id", workerID, "err", err)
	}
	return u
}

func (h *Hub) repoRemoteErr(ctx context.Context, repo store.Repo, workerID string) (string, error) {
	if !repo.Hosted() {
		return repo.RemoteURL, nil
	}
	base, err := h.hubBaseFor(ctx, workerID)
	if err != nil {
		return "", err
	}
	return h.hostedURL(ctx, repo.ID, base)
}

// repoCheckoutPath is machine workerID's checkout of repo ("" when it has none).
func (h *Hub) repoCheckoutPath(ctx context.Context, workerID string, repo store.Repo) (string, bool) {
	remote := repo.RemoteURL
	if repo.Hosted() {
		if remote = h.repoRemote(ctx, repo, workerID); remote == "" {
			return "", false
		}
	}
	return h.WorkerCheckoutPath(ctx, workerID, remote)
}

// repoCloneable reports whether a machine without a checkout of repo can get one: it has
// a remote, or the hub hosts it.
func repoCloneable(repo store.Repo) bool {
	return repo.Hosted() || strings.TrimSpace(repo.RemoteURL) != ""
}

// hostedPathKey is the key of a hosted repo's URL path, whatever the host:
// "git/<project>/<repo>" lower-cased, from a normalized remote URL ("" when it is not one).
func hostedPathKey(normalizedURL string) string {
	_, p, ok := strings.Cut(normalizedURL, "/")
	if !ok {
		return ""
	}
	parts := strings.Split(p, "/")
	if len(parts) != 3 || parts[0] != "git" || parts[1] == "" || parts[2] == "" {
		return ""
	}
	return strings.ToLower(p)
}

// hostedKeys maps each hosted repo's path key to its id.
func (h *Hub) hostedKeys(ctx context.Context, repos []store.Repo) map[string]string {
	out := map[string]string{}
	if h.mods.githost == nil {
		return out
	}
	for _, r := range repos {
		if !r.Hosted() {
			continue
		}
		if p, err := h.mods.githost.URLPath(ctx, r.ID); err == nil {
			if raw, err := url.PathUnescape(p); err == nil {
				// Normalized remote URLs carry the path unescaped.
				p = raw
			}
			out[hostedPathKey(gitutil.NormalizeRemoteURL("http://hub"+p))] = r.ID
		}
	}
	return out
}

// hostedRepoRequest is a new hosted repo (POST /api/projects/{id}/repos with hosted).
type hostedRepoRequest struct {
	Name, DefaultBranch, Pipeline, DeliveryMode, MergeStyle string
	// ImportURL, when set, is fetched into the new repo once: every branch and tag.
	ImportURL string
	// RemoteURL must be empty: a hosted repo has none.
	RemoteURL string
}

// createHostedRepo creates a repo the hub hosts in project projectID: the core's repo
// (identity hosted, no remote URL) and its bare repository, optionally filled from
// ImportURL. Either both exist afterwards or neither.
func (s *Server) createHostedRepo(w http.ResponseWriter, r *http.Request, projectID string, req hostedRepoRequest) {
	ctx := r.Context()
	gh := s.hub.mods.githost
	if gh == nil || gh.Dir() == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "this hub has no git directory, so it hosts no repos"})
		return
	}
	if strings.TrimSpace(req.RemoteURL) != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a repo Syre hosts has no remote_url (import_url fills it from another repository)"})
		return
	}
	name := strings.TrimSpace(req.Name)
	if !githost.ValidName(name) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a hosted repo needs a name that is one URL segment: letters, digits, '.', '_' and '-'"})
		return
	}
	existing, err := s.store.ListRepos(ctx, projectID)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	for _, e := range existing {
		if strings.EqualFold(e.Name, name) {
			writeWorkError(w, fmt.Errorf("%w: the project has a repo named %s", store.ErrDuplicate, e.Name))
			return
		}
	}
	mode, style := strings.TrimSpace(req.DeliveryMode), strings.TrimSpace(req.MergeStyle)
	if !store.ValidDeliveryMode(mode) || !store.ValidMergeStyle(style) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid delivery_mode or merge_style"})
		return
	}
	if !hostedDeliveryMode(mode) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": errHostedPRMode.Error()})
		return
	}
	pipelineText, err := normalizeRepoPipeline(req.Pipeline)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	branch := strings.TrimSpace(req.DefaultBranch)
	if branch == "" {
		branch = "main"
	}
	if !githost.ValidBranch(branch) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid default_branch " + branch})
		return
	}
	sid, err := s.store.NewSID(ctx, ids.Repo)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	repo := store.Repo{
		ID: ids.UUID(), SID: sid, ProjectIDs: []string{projectID}, Name: name, Identity: store.RepoIdentityHosted,
		DefaultBranch: branch, Pipeline: pipelineText, DeliveryMode: mode, MergeStyle: style, CreatedAt: time.Now().UTC(),
	}
	if err := s.store.CreateRepo(ctx, repo); err != nil {
		writeWorkError(w, err)
		return
	}
	undo := func() {
		if err := gh.Discard(context.WithoutCancel(ctx), repo.ID); err != nil {
			s.logger.Warn("discard a hosted repo whose creation failed", "repo", name, "err", err)
		}
		if err := s.store.DeleteRepo(context.WithoutCancel(ctx), repo.ID); err != nil {
			s.logger.Warn("delete a hosted repo whose creation failed", "repo", name, "err", err)
		}
	}
	if _, err := gh.Create(ctx, repo.ID, projectID, branch); err != nil {
		undo()
		writeGitHostError(w, err)
		return
	}
	if src := strings.TrimSpace(req.ImportURL); src != "" {
		imported, err := gh.Import(ctx, repo.ID, src)
		if err != nil {
			undo()
			writeGitHostError(w, err)
			return
		}
		if imported != "" && imported != repo.DefaultBranch {
			repo.DefaultBranch = imported
			if err := s.store.UpdateRepo(ctx, repo); err != nil {
				s.logger.Warn("record an imported repo's default branch failed", "repo", name, "err", err)
			}
		}
	}
	created, err := s.store.GetRepo(ctx, repo.ID)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.recordAudit(ctx, store.AuditEvent{Action: "repo.hosted.create", Message: "Created hosted repo " + name,
		MetaJSON: auditMeta(map[string]any{"repo": created.SID, "imported": strings.TrimSpace(req.ImportURL) != ""})})
	s.hub.broadcastFleetUpdate(protocol.FleetKindRepo, created)
	writeJSON(w, http.StatusCreated, s.repoViews(r, []store.Repo{created}, false)[0])
}

// writeGitHostError maps the git host's errors to status codes.
func writeGitHostError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, githost.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
	case errors.Is(err, githost.ErrInvalid):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
	}
}
