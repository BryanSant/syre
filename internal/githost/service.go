package githost

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
)

// Project is a project as the git host names it.
type Project struct {
	ID   string
	SID  string
	Name string
}

// CoreRepo is the legacy core's repo as the git host needs it.
type CoreRepo struct {
	ID            string
	SID           string
	Name          string
	DefaultBranch string
	// Hosted: the repo's identity is the hub (store.RepoIdentityHosted).
	Hosted bool
	// Projects are the projects the repo is in.
	Projects []Project
}

// Repos is what the domain needs of the legacy core's projects and repos. Errors wrap
// ErrNotFound for what does not exist.
type Repos interface {
	Repo(ctx context.Context, id string) (CoreRepo, error)
	// Find finds the repo named (or with the sid) repoRef in the project named (or with
	// the sid) projectRef.
	Find(ctx context.Context, projectRef, repoRef string) (CoreRepo, error)
}

// Credentials gives the machines the hub attaches to itself (its own, or over SSH,
// which have no credential of their own) one to fetch and push hosted repos with.
type Credentials interface {
	// ForMachine mints a credential for machine and revokes the ones minted for it
	// before; ok is false when the machine needs none (it joined with its own, or the
	// hub runs without authentication).
	ForMachine(ctx context.Context, machineID string) (credential string, ok bool, err error)
}

// Deps is what a Service is built from.
type Deps struct {
	Store Store
	Repos Repos
	// Events is kicked after a recorded change put RefsUpdated in the outbox.
	Events *events.Bus
	// Fleet tells the domain about machines linking (nil: no machine gets a credential).
	Fleet fleet.Dispatcher
	// Credentials mints machines' credentials (nil: none are handed out).
	Credentials Credentials
	// Machines finds mirrors' machines and machines by their fleet key (nil: no mirrors,
	// and no machine signs in over SSH).
	Machines Machines
	// Blobs keeps the bundles mirrors fetch over their link (nil: no mirrors).
	Blobs blob.Store
	// Remotes lists the repos with an external remote, whose default branch the hub
	// polls (nil: no polling).
	Remotes Remotes
	// Dir is the git directory, absolute ("": the hub hosts no repos).
	Dir    string
	Config Config
	// Background runs the mirror syncs a machine that links missed (bundling a repo can
	// take a while): the hub's shutdown cancels them and waits for them before it closes
	// the database and the git directory. Required with mirrors.
	Background Background
	Logger     *slog.Logger
}

// Background runs work on the hub's lifetime.
type Background interface {
	// Go runs fn on a goroutine the hub waits for, with the hub's lifetime context; it
	// reports false (and does not run fn) once the hub is shutting down.
	Go(fn func(ctx context.Context)) bool
}

// Service is the git host's contract: the controller's repo REST and dispatch, the
// smart HTTP handler (githosthttp) and the SSH server call these methods only.
type Service struct {
	store    Store
	repos    Repos
	bus      *events.Bus
	fleet    fleet.Dispatcher
	creds    Credentials
	machines Machines
	blobs    blob.Store
	remotes  Remotes
	dir      string
	cfg      Config
	bg       Background
	logger   *slog.Logger

	// locks serializes the writes to each repo (pushes, imports): the refs recorded
	// before and after one are its own. Mirror syncs of a repo are serialized under the
	// key "mirror:<repo id>".
	mu    sync.Mutex
	locks map[string]*sync.Mutex
	// ssh is the hub's SSH server (SetSSH).
	ssh SSHInfo
}

// New builds the Service. With a Fleet and Credentials it hands each machine the hub
// attaches to a credential when it links (protocol githost.credential); with a Fleet,
// Machines and Blobs it keeps hosted repos' mirrors on machines (mirror.go).
func New(d Deps) (*Service, error) {
	s := &Service{store: d.Store, repos: d.Repos, bus: d.Events, fleet: d.Fleet, creds: d.Credentials, machines: d.Machines,
		blobs: d.Blobs, remotes: d.Remotes, dir: d.Dir, cfg: d.Config, bg: d.Background, logger: cmp.Or(d.Logger, slog.Default()), locks: map[string]*sync.Mutex{}}
	if s.cfg.Timeout <= 0 {
		s.cfg.Timeout = DefaultTimeout
	}
	if s.dir != "" {
		if !filepath.IsAbs(s.dir) {
			return nil, fmt.Errorf("the git directory %q is not absolute", s.dir)
		}
		if err := os.MkdirAll(s.dir, 0o700); err != nil {
			return nil, fmt.Errorf("create the git directory: %w", err)
		}
	}
	if d.Fleet != nil && d.Credentials != nil {
		d.Fleet.Watch("", fleet.Watcher{Linked: s.linked})
	}
	if s.mirrors() {
		if s.bg == nil {
			return nil, errors.New("the git host keeps mirrors but has no Background to sync them on")
		}
		d.Fleet.Handle(protocol.MsgGitMirrorSynced, s.onMirrorSynced)
		d.Fleet.Watch("", fleet.Watcher{Linked: s.mirrorLinked})
	}
	return s, nil
}

// Dir is the git directory ("" when the hub hosts no repos).
func (s *Service) Dir() string { return s.dir }

// Config is the git host's configuration.
func (s *Service) Config() Config { return s.cfg }

// Path is the absolute path of r's bare repository.
func (s *Service) Path(r Repo) string { return filepath.Join(s.dir, filepath.FromSlash(r.Dir)) }

func (s *Service) enabled() error {
	if s.dir == "" {
		return fmt.Errorf("%w: this hub has no git directory", ErrInvalid)
	}
	return nil
}

// lock serializes writes to repoID.
func (s *Service) lock(repoID string) func() {
	s.mu.Lock()
	l := s.locks[repoID]
	if l == nil {
		l = &sync.Mutex{}
		s.locks[repoID] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// branchName is what a default branch may be named.
var branchName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)

// ValidBranch reports whether b can be a hosted repo's default branch.
func ValidBranch(b string) bool {
	return branchName.MatchString(b) && gitutil.ValidRef(b) && !strings.HasPrefix(b, "syre/")
}

// ValidName reports whether a repo (or the project it is created in) can be named name
// in a hosted repo's URL: one path segment of letters, digits, '.', '_' and '-'.
func ValidName(name string) bool {
	return name != "" && gitutil.ValidatePathSegment(name) == nil && segment.MatchString(name) && !strings.HasSuffix(name, ".git")
}

var segment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// Create makes the bare repository of the core's hosted repo repoID, in the directory of
// project projectID (one of its projects), with defaultBranch as its HEAD ("": main).
func (s *Service) Create(ctx context.Context, repoID, projectID, defaultBranch string) (Repo, error) {
	if err := s.enabled(); err != nil {
		return Repo{}, err
	}
	core, err := s.repos.Repo(ctx, repoID)
	if err != nil {
		return Repo{}, err
	}
	if !core.Hosted {
		return Repo{}, fmt.Errorf("%w: repo %s is not hosted by the hub", ErrInvalid, core.Name)
	}
	if !ValidName(core.Name) {
		return Repo{}, fmt.Errorf("%w: a hosted repo's name is one URL segment (letters, digits, '.', '_', '-'), not %q", ErrInvalid, core.Name)
	}
	branch := cmp.Or(strings.TrimSpace(defaultBranch), "main")
	if !ValidBranch(branch) {
		return Repo{}, fmt.Errorf("%w: default branch %q", ErrInvalid, branch)
	}
	var proj Project
	for _, p := range core.Projects {
		if p.ID == projectID {
			proj = p
		}
	}
	if proj.ID == "" || proj.SID == "" || core.SID == "" {
		return Repo{}, fmt.Errorf("%w: repo %s is not in project %s", ErrInvalid, core.Name, projectID)
	}
	if _, err := s.store.Get(ctx, repoID); err == nil {
		return Repo{}, fmt.Errorf("%w: repo %s is hosted already", ErrInvalid, core.Name)
	}
	r := Repo{RepoID: repoID, ProjectID: projectID, Dir: proj.SID + "/" + core.SID + ".git", CreatedAt: time.Now().UTC()}
	abs := s.Path(r)
	if _, err := os.Stat(abs); err == nil {
		return Repo{}, fmt.Errorf("%w: %s exists already", ErrInvalid, abs)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return Repo{}, fmt.Errorf("create %s: %w", filepath.Dir(abs), err)
	}
	if err := InitBare(ctx, abs, branch); err != nil {
		_ = os.RemoveAll(abs) // a half-made repo must not stay behind; the create failed
		return Repo{}, err
	}
	if err := s.store.Create(ctx, r); err != nil {
		_ = os.RemoveAll(abs) // the row is the repo's record: without it the directory is junk
		return Repo{}, err
	}
	s.logger.Info("hosted repo created", "repo", core.Name, "dir", abs)
	return r, nil
}

// RemoteSource reports whether source names a repository on another host: an https,
// http, ssh or git URL, or the scp form user@host:path. A path on the hub (plain,
// file:// or a Windows drive) and git's transport helpers (ext::, fd::) are not: a
// caller must not be able to copy what the hub's own disk holds.
func RemoteSource(source string) bool {
	if source == "" || strings.HasPrefix(source, "-") || strings.Contains(source, "::") || strings.ContainsAny(source, "\\\n\r") {
		return false
	}
	if scheme, rest, ok := strings.Cut(source, "://"); ok {
		switch strings.ToLower(scheme) {
		case "https", "http", "ssh", "git":
		default:
			return false
		}
		u, err := url.Parse(source)
		return err == nil && u.Hostname() != "" && rest != ""
	}
	// The scp form: [user@]host:path. Git reads it as remote only when no slash comes
	// before the colon; a one-letter host is a Windows drive.
	host, path, ok := strings.Cut(source, ":")
	if !ok || path == "" || strings.Contains(host, "/") {
		return false
	}
	if at := strings.LastIndex(host, "@"); at >= 0 {
		host = host[at+1:]
	}
	return len(host) > 1
}

// Import fetches every branch and tag of source (a remote URL the hub can reach) into
// the hosted repo repoID, once, as a mirror push would, and points its HEAD at source's
// default branch. The change is recorded and published like a push. It returns the
// default branch.
func (s *Service) Import(ctx context.Context, repoID, source string) (string, error) {
	source = strings.TrimSpace(source)
	if !RemoteSource(source) {
		return "", fmt.Errorf("%w: import source %q is not a remote URL (https, http, ssh or git); push a local repository instead", ErrInvalid, redactURL(source))
	}
	r, err := s.Get(ctx, repoID)
	if err != nil {
		return "", err
	}
	defer s.lock(repoID)()
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	dir := s.Path(r)
	if _, err := s.git(ctx, dir, nil, "fetch", "--quiet", "--no-write-fetch-head", source,
		"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*"); err != nil {
		return "", fmt.Errorf("import from %s: %w", redactURL(source), err)
	}
	branch := ""
	if out, err := s.git(ctx, dir, nil, "ls-remote", "--symref", source, "HEAD"); err == nil {
		for line := range strings.SplitSeq(out, "\n") {
			if rest, ok := strings.CutPrefix(line, "ref: refs/heads/"); ok {
				branch, _, _ = strings.Cut(rest, "\t")
				break
			}
		}
	}
	if branch != "" && ValidBranch(branch) {
		if err := s.setHead(ctx, dir, branch); err != nil {
			return "", err
		}
	}
	head, _ := s.head(ctx, dir) //nolint:errcheck // a repo with no HEAD branch yet has none to report
	if err := s.record(ctx, r, hubapi.Principal{Kind: hubapi.PrincipalPerson, Name: "import from " + redactURL(source)}); err != nil {
		return "", err
	}
	return head, nil
}

// redactURL drops a URL's user information (a token in https://user:token@host).
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = nil
	return u.String()
}

// SetDefaultBranch points the hosted repo's HEAD at branch (the core's default branch
// changed).
func (s *Service) SetDefaultBranch(ctx context.Context, repoID, branch string) error {
	if !ValidBranch(branch) {
		return fmt.Errorf("%w: default branch %q", ErrInvalid, branch)
	}
	r, err := s.Get(ctx, repoID)
	if err != nil {
		return err
	}
	return s.setHead(ctx, s.Path(r), branch)
}

func (s *Service) setHead(ctx context.Context, dir, branch string) error {
	_, err := s.git(ctx, dir, nil, "symbolic-ref", "HEAD", "refs/heads/"+branch)
	return err
}

// head is the bare repository's HEAD branch.
func (s *Service) head(ctx context.Context, dir string) (string, error) { return Head(ctx, dir) }

// Get returns the hosted repo of the core's repo repoID.
func (s *Service) Get(ctx context.Context, repoID string) (Repo, error) {
	if err := s.enabled(); err != nil {
		return Repo{}, err
	}
	return s.store.Get(ctx, repoID)
}

// List lists the hosted repos.
func (s *Service) List(ctx context.Context) ([]Repo, error) {
	if s.dir == "" {
		return nil, nil
	}
	return s.store.List(ctx)
}

// Resolve finds the hosted repo a URL names: the repo named (or with the sid) repoRef,
// with or without ".git", in the project named (or with the sid) projectRef.
func (s *Service) Resolve(ctx context.Context, projectRef, repoRef string) (Repo, error) {
	if err := s.enabled(); err != nil {
		return Repo{}, err
	}
	repoRef = strings.TrimSuffix(repoRef, ".git")
	core, err := s.repos.Find(ctx, projectRef, repoRef)
	if err != nil {
		return Repo{}, err
	}
	if !core.Hosted {
		return Repo{}, fmt.Errorf("%w: %s/%s is not hosted by this hub", ErrNotFound, projectRef, repoRef)
	}
	return s.store.Get(ctx, core.ID)
}

// URLPath is the path of the hosted repo repoID on the hub ("/git/<project>/<repo>.git"),
// by the current names of the repo and of the project it was created in (or, once it
// left that project, its first). The hub's address goes in front of it.
func (s *Service) URLPath(ctx context.Context, repoID string) (string, error) {
	r, err := s.Get(ctx, repoID)
	if err != nil {
		return "", err
	}
	core, err := s.repos.Repo(ctx, repoID)
	if err != nil {
		return "", err
	}
	if len(core.Projects) == 0 {
		return "", fmt.Errorf("%w: repo %s is in no project", ErrNotFound, core.Name)
	}
	proj := core.Projects[0]
	for _, p := range core.Projects {
		if p.ID == r.ProjectID {
			proj = p
		}
	}
	return "/git/" + url.PathEscape(proj.Name) + "/" + url.PathEscape(core.Name) + ".git", nil
}

// Size is the bytes the hosted repo takes on disk.
func (s *Service) Size(ctx context.Context, repoID string) (int64, error) {
	r, err := s.Get(ctx, repoID)
	if err != nil {
		return 0, err
	}
	var n int64
	err = filepath.WalkDir(s.Path(r), func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n, err
}

// DefaultBranch is the hosted repo's HEAD branch.
func (s *Service) DefaultBranch(ctx context.Context, repoID string) (string, error) {
	r, err := s.Get(ctx, repoID)
	if err != nil {
		return "", err
	}
	return s.head(ctx, s.Path(r))
}

// Clone clones branch of the hosted repo repoID into dir (which must not exist), for the
// hub's own work on it (a gitops deploy's commit).
func (s *Service) Clone(ctx context.Context, repoID, branch, dir string) error {
	r, err := s.Get(ctx, repoID)
	if err != nil {
		return err
	}
	if !ValidBranch(branch) {
		return fmt.Errorf("%w: branch %q", ErrInvalid, branch)
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	if _, err := s.git(ctx, "", nil, "clone", "--quiet", "--no-local", "--branch", branch, "--single-branch", "--", s.Path(r), dir); err != nil {
		return fmt.Errorf("clone branch %s: %w", branch, err)
	}
	return nil
}

// PushFrom updates branch of the hosted repo repoID to HEAD of src, a clone the hub made
// (Clone) and committed to: a fast-forward only (ErrConflict when the branch moved on
// since). It holds the repo's lock like a push and is recorded and published like one,
// by by.
func (s *Service) PushFrom(ctx context.Context, repoID, src, branch string, by hubapi.Principal) error {
	r, err := s.Get(ctx, repoID)
	if err != nil {
		return err
	}
	if !ValidBranch(branch) {
		return fmt.Errorf("%w: branch %q", ErrInvalid, branch)
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	defer s.lock(repoID)()
	_, perr := s.git(ctx, src, nil, "push", "--quiet", "--porcelain", s.Path(r), "HEAD:refs/heads/"+branch)
	if err := s.record(context.WithoutCancel(ctx), r, by); err != nil {
		s.logger.Warn("record a push failed; the hub publishes it when it starts", "repo_id", repoID, "err", err)
	}
	if perr != nil {
		if pushRejected(perr) {
			return fmt.Errorf("%w: %s moved on: %w", ErrConflict, branch, perr)
		}
		return perr
	}
	return nil
}

// pushRejected reports a `git push --porcelain` that failed because the remote refused
// to move a ref (its status line, on stdout, flags it "!" and says "[rejected]": the
// branch moved on, not fast-forward).
func pushRejected(err error) bool {
	var gerr *gitutil.Error
	if !errors.As(err, &gerr) {
		return false
	}
	for line := range strings.SplitSeq(gerr.Stdout, "\n") {
		if flag, rest, ok := strings.Cut(line, "\t"); ok && flag == "!" && strings.Contains(rest, "[rejected]") {
			return true
		}
	}
	return false
}

// Session is one git request (smart HTTP) or conversation (SSH) on a hosted repo.
type Session struct {
	Principal hubapi.Principal
	Repo      Repo
	Service   GitService
	// Stateless: one smart HTTP request (--stateless-rpc); false: the whole conversation
	// over one stream (SSH).
	Stateless bool
	// Advertise: only the refs advertisement (GET info/refs); needs Stateless.
	Advertise bool
	// Protocol is the client's Git-Protocol header (GIT_PROTOCOL: "version=2").
	Protocol string
	Stdin    io.Reader
	Stdout   io.Writer
}

// waitDelay is how long a session waits for its streams once git exited.
const waitDelay = 5 * time.Second

// gitProtocol is what may pass through to GIT_PROTOCOL.
var gitProtocol = regexp.MustCompile(`^[A-Za-z0-9=:._,-]{1,200}$`)

// Serve runs git's side of a session after checking the principal may. A push holds the
// repo's lock, and the refs it changed are recorded and published (RefsUpdated) when
// receive-pack ends, whether or not every ref was accepted.
func (s *Service) Serve(ctx context.Context, sess Session) error {
	if err := Authorize(sess.Principal, sess.Service); err != nil {
		return err
	}
	if sess.Advertise && !sess.Stateless {
		return fmt.Errorf("%w: an advertisement alone is a stateless request", ErrInvalid)
	}
	if err := s.enabled(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	args := []string{strings.TrimPrefix(string(sess.Service), "git-")}
	if sess.Stateless {
		args = append(args, "--stateless-rpc")
	}
	if sess.Advertise {
		args = append(args, "--advertise-refs")
	}
	args = append(args, s.Path(sess.Repo))
	var env []string
	if p := strings.TrimSpace(sess.Protocol); p != "" && gitProtocol.MatchString(p) {
		env = append(env, "GIT_PROTOCOL="+p)
	}
	push := sess.Service == ReceivePack && !sess.Advertise
	if push {
		defer s.lock(sess.Repo.RepoID)()
	}
	cmd := gitutil.Command(ctx, "", args...)
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdin, cmd.Stdout = sess.Stdin, sess.Stdout
	// Once git exits, a client that keeps its side of the stream open does not hold the
	// session: the copy of its input stops after a moment.
	cmd.WaitDelay = waitDelay
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if errors.Is(runErr, exec.ErrWaitDelay) {
		runErr = nil // git exited cleanly; only the client's open input was cut off
	}
	if push {
		// What landed is recorded even when receive-pack failed part way (some refs
		// accepted, the client gone): the refs on disk are the truth.
		if err := s.record(context.WithoutCancel(ctx), sess.Repo, sess.Principal); err != nil {
			s.logger.Warn("record a push failed; the hub publishes it when it starts", "repo_id", sess.Repo.RepoID, "err", err)
		}
	}
	if runErr != nil {
		return fmt.Errorf("git %s: %w: %s", args[0], runErr, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// Snapshot reads every ref of the bare repository dir.
func (s *Service) Snapshot(ctx context.Context, dir string) (Refs, error) { return snapshot(ctx, dir) }

// record compares r's refs on disk with the ones recorded and, when they differ, records
// them with a RefsUpdated event in one transaction. Callers hold r's lock.
func (s *Service) record(ctx context.Context, r Repo, by hubapi.Principal) error {
	dir := s.Path(r)
	after, err := s.Snapshot(ctx, dir)
	if err != nil {
		return err
	}
	before, err := s.store.Refs(ctx, r.RepoID)
	if err != nil {
		return err
	}
	changes := Diff(before, after)
	if len(changes) == 0 {
		return nil
	}
	head, _ := s.head(ctx, dir) //nolint:errcheck // an event without the HEAD branch: the pipeline uses the repo's own default branch
	ev := RefsUpdated{RepoID: r.RepoID, ProjectID: r.ProjectID, DefaultBranch: head, Pusher: by.Name, PusherKind: by.Kind,
		Changes: changes, At: time.Now().UTC()}
	if err := s.store.RecordRefs(ctx, r.RepoID, after, ev); err != nil {
		return err
	}
	if s.bus != nil {
		s.bus.Kick()
	}
	s.logger.Info("hosted repo refs updated", "repo_id", r.RepoID, "by", by.Name, "changes", len(changes))
	return nil
}

// Reconcile records the refs of every hosted repo that changed without being recorded
// (the hub stopped between a push and its record), publishing RefsUpdated for them.
func (s *Service) Reconcile(ctx context.Context) error {
	repos, err := s.List(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range repos {
		if _, err := os.Stat(s.Path(r)); err != nil {
			s.logger.Warn("a hosted repo's directory is missing", "repo_id", r.RepoID, "dir", s.Path(r), "err", err)
			continue
		}
		unlock := s.lock(r.RepoID)
		err := s.record(ctx, r, hubapi.Principal{})
		unlock()
		if err != nil {
			errs = append(errs, fmt.Errorf("repo %s: %w", r.RepoID, err))
		}
	}
	return errors.Join(errs...)
}

// Discard removes a hosted repo that was just created, directory and row (its creation
// failed part way, as an import that could not fetch): nothing is kept.
func (s *Service) Discard(ctx context.Context, repoID string) error {
	r, err := s.Get(ctx, repoID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer s.lock(repoID)()
	if err := os.RemoveAll(s.Path(r)); err != nil {
		return err
	}
	return s.store.Delete(ctx, repoID)
}

// DeletedDir is where a deleted hosted repo's directory goes, under the git directory: a
// person deletes it from there for good.
const DeletedDir = "deleted"

// OnRepoDeleted forgets a deleted repo's polled head; for a hosted repo it moves its bare
// repository to <git dir>/deleted (the hub may have been its only copy) and forgets it.
// Deleting nothing is fine.
func (s *Service) OnRepoDeleted(ctx context.Context, _ events.Meta, ev events.RepoDeleted) error {
	if ev.RepoID == "" {
		return nil
	}
	if err := s.store.DeleteRemoteHead(ctx, ev.RepoID); err != nil {
		return err
	}
	if s.dir == "" {
		return nil
	}
	r, err := s.store.Get(ctx, ev.RepoID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer s.lock(r.RepoID)()
	src := s.Path(r)
	if _, err := os.Stat(src); err == nil {
		dst := filepath.Join(s.dir, DeletedDir, strings.TrimSuffix(path.Base(r.Dir), ".git")+"-"+time.Now().UTC().Format("20060102T150405Z")+".git")
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		if err := os.Rename(src, dst); err != nil {
			return fmt.Errorf("move %s to %s: %w", src, dst, err)
		}
		s.logger.Info("hosted repo deleted; its repository was kept", "repo_id", r.RepoID, "dir", dst)
	}
	return s.store.Delete(ctx, r.RepoID)
}

// linked hands a machine the hub attaches to its git credential.
func (s *Service) linked(ctx context.Context, link fleet.Link, _ []string) {
	cred, ok, err := s.creds.ForMachine(ctx, link.Machine)
	if err != nil {
		s.logger.Warn("mint a machine's git credential failed", "worker_id", link.Machine, "err", err)
		return
	}
	if !ok {
		return
	}
	if err := s.fleet.Reply(ctx, link, protocol.MsgGitCredential, protocol.GitCredential{Credential: protocol.Secret(cred)}); err != nil {
		s.logger.Warn("send a machine its git credential failed", "worker_id", link.Machine, "err", err)
	}
}

// git runs git in dir ("" for none) with extra environment and returns its trimmed
// output.
func (s *Service) git(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	return runGit(ctx, dir, env, nil, args...)
}
