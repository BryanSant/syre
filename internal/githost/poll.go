package githost

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/events"
)

// Ref polling: pushes made outside Syre. The hub adds no public endpoint (no webhook), so
// for every repo with an external remote it reads the remote's default branch head at an
// interval (git ls-remote: one small request with protocol v2's ref prefix, for any
// forge or plain git server, and no API rate limit) and, when it moved, publishes
// RefsUpdated (Polled) in the transaction that records the new head: the event a push to
// a hosted repo publishes, so the pipeline domain runs the new head.
//
// A commit Syre delivered itself is not built twice: delivery's MergeLanded records the
// merge as the known head (OnMergeLanded), so the next poll sees no change; and when a
// poll still beats that event, the pipeline domain queues a polled head only if no run
// of that commit exists (pipeline.Request.Once).

// RemoteRepo is a repo with an external remote, as polling needs it.
type RemoteRepo struct {
	ID        string
	ProjectID string
	Name      string
	RemoteURL string
	// DefaultBranch is the repo's configured default branch ("": the remote's HEAD).
	DefaultBranch string
}

// Remotes is what polling needs of the legacy core and the hub's credentials.
type Remotes interface {
	// RemoteRepos lists the repos with an external remote (not hosted).
	RemoteRepos(ctx context.Context) ([]RemoteRepo, error)
	// GitEnv is the environment git reads remoteURL with: an authorization header made
	// from the token the hub stores for its host, or nil (git's own credential helpers).
	GitEnv(ctx context.Context, remoteURL string) []string
}

// RemoteHead is what the hub last read of a polled repo's default branch.
type RemoteHead struct {
	RepoID string `json:"repo_id"`
	Branch string `json:"branch"`
	SHA    string `json:"sha"`
	// Failures counts the polls that failed in a row (each doubles the wait); Error is
	// the last one's.
	Failures  int       `json:"failures,omitzero"`
	Error     string    `json:"error,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
	NextAt    time.Time `json:"next_at"`
	// ChangedAt is when SHA last changed (by a poll or a delivery Syre made).
	ChangedAt time.Time `json:"changed_at"`
}

// Polling's defaults (hub.toml [git] poll_seconds).
const (
	DefaultPollInterval = time.Minute
	// MaxPollBackoff bounds the wait after failed polls.
	MaxPollBackoff = 30 * time.Minute
	// pollTimeout bounds one ls-remote.
	pollTimeout = 30 * time.Second
)

// pollInterval is the configured interval (negative: polling is off).
func (s *Service) pollInterval() time.Duration {
	switch {
	case s.cfg.PollInterval < 0:
		return -1
	case s.cfg.PollInterval == 0:
		return DefaultPollInterval
	}
	return s.cfg.PollInterval
}

// backoff is the wait after n failed polls in a row: the interval doubled per failure,
// at most MaxPollBackoff.
func backoff(interval time.Duration, n int) time.Duration {
	d := interval
	for i := 0; i < n && d < MaxPollBackoff; i++ {
		d *= 2
	}
	return min(d, max(MaxPollBackoff, interval))
}

// RunPolls polls the remotes until ctx ends: a pass every quarter interval (the first
// after one), each repo when it is due. Nothing when polling is off or the domain has no
// Remotes.
func (s *Service) RunPolls(ctx context.Context) {
	interval := s.pollInterval()
	if interval < 0 || s.remotes == nil {
		return
	}
	t := time.NewTicker(max(interval/4, 50*time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := s.PollRemotes(ctx, time.Now().UTC()); err != nil && ctx.Err() == nil {
			s.logger.Warn("poll the repos' remotes failed", "err", err)
		}
	}
}

// PollRemotes reads the default branch head of every repo whose poll is due at now, and
// publishes RefsUpdated for each that moved. A repo seen the first time is recorded
// only: what was there before Syre looked is not a push.
func (s *Service) PollRemotes(ctx context.Context, now time.Time) error {
	if s.remotes == nil {
		return nil
	}
	repos, err := s.remotes.RemoteRepos(ctx)
	if err != nil {
		return err
	}
	interval := max(s.pollInterval(), 0)
	for _, r := range repos {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		prev, err := s.store.RemoteHead(ctx, r.ID)
		known := err == nil
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if known && now.Before(prev.NextAt) {
			continue
		}
		if err := s.pollOne(ctx, r, interval, now); err != nil {
			return err
		}
	}
	return nil
}

// pollOne reads one repo's head and records it (with RefsUpdated when it moved), under
// the repo's poll lock: a delivery recording its merge (OnMergeLanded) goes before or
// after, never between the read of the last head and the record of the new one.
func (s *Service) pollOne(ctx context.Context, r RemoteRepo, interval time.Duration, now time.Time) error {
	defer s.lock("poll:" + r.ID)()
	prev, err := s.store.RemoteHead(ctx, r.ID)
	known := err == nil
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	sha, branch, err := s.lsRemote(ctx, r)
	next := RemoteHead{RepoID: r.ID, Branch: prev.Branch, SHA: prev.SHA, CheckedAt: now, ChangedAt: prev.ChangedAt}
	if err != nil {
		next.Failures, next.Error = prev.Failures+1, err.Error()
		next.NextAt = now.Add(backoff(interval, next.Failures))
		if prev.Failures == 0 {
			s.logger.Warn("poll a repo's remote failed", "repo", r.Name, "err", err)
		}
		if perr := s.store.PutRemoteHead(ctx, next); perr != nil {
			s.logger.Warn("record a failed poll failed", "repo", r.Name, "err", perr)
		}
		return nil
	}
	next.NextAt = now.Add(interval)
	var evs []events.Event
	if !known || branch != prev.Branch {
		// The first look, or another default branch: a baseline, not a push.
		next.Branch, next.SHA, next.ChangedAt = branch, sha, now
	} else if sha != prev.SHA {
		next.SHA, next.ChangedAt = sha, now
		evs = append(evs, RefsUpdated{RepoID: r.ID, ProjectID: r.ProjectID, DefaultBranch: branch, Polled: true, At: now,
			Changes: []RefChange{{Ref: "refs/heads/" + branch, Old: prev.SHA, New: sha}}})
	}
	if err := s.store.PutRemoteHead(ctx, next, evs...); err != nil {
		s.logger.Warn("record a polled head failed", "repo", r.Name, "err", err)
		return nil
	}
	if len(evs) > 0 {
		s.logger.Info("a push outside Syre moved a repo's default branch", "repo", r.Name, "branch", branch, "old", short(prev.SHA), "new", short(sha))
		if s.bus != nil {
			s.bus.Kick()
		}
	}
	return nil
}

// lsRemote reads r's default branch head: the configured branch, else the remote's HEAD.
func (s *Service) lsRemote(ctx context.Context, r RemoteRepo) (sha, branch string, err error) {
	ctx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()
	env := s.remotes.GitEnv(ctx, r.RemoteURL)
	if b := strings.TrimSpace(r.DefaultBranch); b != "" {
		out, err := runGit(ctx, "", env, nil, "ls-remote", "--", r.RemoteURL, "refs/heads/"+b)
		if err != nil {
			return "", "", redacted(err, r.RemoteURL)
		}
		for _, line := range strings.Split(out, "\n") {
			if sha, ref, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && ref == "refs/heads/"+b {
				return sha, b, nil
			}
		}
		return "", "", fmt.Errorf("the remote has no branch %s", b)
	}
	out, err := runGit(ctx, "", env, nil, "ls-remote", "--symref", "--", r.RemoteURL, "HEAD")
	if err != nil {
		return "", "", redacted(err, r.RemoteURL)
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if target, ok := strings.CutPrefix(line, "ref: "); ok {
			if ref, _, ok := strings.Cut(target, "\t"); ok {
				branch = strings.TrimPrefix(ref, "refs/heads/")
			}
		} else if h, ref, ok := strings.Cut(line, "\t"); ok && ref == "HEAD" {
			sha = h
		}
	}
	if sha == "" || branch == "" {
		return "", "", errors.New("the remote names no default branch (HEAD)")
	}
	return sha, branch, nil
}

// redacted keeps a remote URL's credentials (https://user:token@host/...) out of an
// error that quotes git's command line.
func redacted(err error, remote string) error {
	if clean := redactURL(remote); clean != remote {
		return errors.New(strings.ReplaceAll(err.Error(), remote, clean))
	}
	return err
}

// OnMergeLanded records a merge Syre delivered into a polled repo's default branch as
// its head, so the next poll does not take it for a push. Without the merge commit (the
// forge did not name it) the remote is read now. Recording is idempotent; a newer head a
// poll already recorded is kept.
func (s *Service) OnMergeLanded(ctx context.Context, m events.Meta, ev events.MergeLanded) error {
	if s.remotes == nil || ev.RepoID == "" || s.pollInterval() < 0 {
		return nil
	}
	defer s.lock("poll:" + ev.RepoID)()
	prev, err := s.store.RemoteHead(ctx, ev.RepoID)
	if errors.Is(err, ErrNotFound) {
		return nil // never polled: the first poll's baseline takes the merge
	}
	if err != nil {
		return err
	}
	if prev.Branch != ev.Branch || !prev.ChangedAt.Before(m.At) {
		return nil
	}
	if ev.SHA == "" {
		repos, err := s.remotes.RemoteRepos(ctx)
		if err != nil {
			return err
		}
		for _, r := range repos {
			if r.ID == ev.RepoID {
				sha, branch, err := s.lsRemote(ctx, r)
				if err != nil || branch != prev.Branch {
					return nil //nolint:nilerr // the next poll reads it; the pipeline's Once keeps it to one run
				}
				ev.SHA = sha
			}
		}
		if ev.SHA == "" {
			return nil
		}
	}
	prev.SHA, prev.ChangedAt = ev.SHA, m.At
	return s.store.PutRemoteHead(ctx, prev)
}

// RemoteHeads are what the hub last read of each polled repo.
func (s *Service) RemoteHeads(ctx context.Context) ([]RemoteHead, error) {
	return s.store.ListRemoteHeads(ctx)
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
