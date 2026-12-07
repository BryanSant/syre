package githost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

// Shadow repos (docs/design/snapshots.md): every repo Syre works in, hosted or not, has a
// bare shadow repo on the hub holding its chats' turn snapshots, which the snapshot
// domain fills and reads. They live with the hosted repos, at <git dir>/shadow/<repo
// id>.git, made by the same bare-repo machinery; a shadow repo is not a hosted repo and
// no URL serves it. A hosted repo's shadow borrows its objects (objects/info/alternates),
// so the commits pushed to it never travel again.

// ShadowDir is the shadow repos' directory under the git directory.
const ShadowDir = "shadow"

// shadowName is what a shadow repo is named by: a repo id.
var shadowName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ShadowPath is where repoID's shadow repo is (it may not exist yet).
func (s *Service) ShadowPath(repoID string) (string, error) {
	if err := s.enabled(); err != nil {
		return "", err
	}
	if !shadowName.MatchString(repoID) {
		return "", fmt.Errorf("%w: invalid repo id %q", ErrInvalid, repoID)
	}
	return filepath.Join(s.dir, ShadowDir, repoID+".git"), nil
}

// Shadow is repoID's shadow repo, made on first use.
func (s *Service) Shadow(ctx context.Context, repoID string) (string, error) {
	dir, err := s.ShadowPath(repoID)
	if err != nil {
		return "", err
	}
	defer s.lock("shadow:" + repoID)()
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil {
		return dir, nil
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return "", err
	}
	if err := InitBare(ctx, dir, "main"); err != nil {
		_ = os.RemoveAll(dir) // a half-made repo is no repo
		return "", err
	}
	// No reflog: snapshot refs come and go, and a reflog would keep reaped turns' objects.
	if _, err := runGit(ctx, dir, nil, nil, "config", "core.logAllRefUpdates", "false"); err != nil {
		return "", err
	}
	if r, err := s.store.Get(ctx, repoID); err == nil {
		objects := filepath.Join(s.Path(r), "objects")
		if err := os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(filepath.ToSlash(objects)+"\n"), 0o600); err != nil {
			return "", err
		}
	} else if !errors.Is(err, ErrNotFound) {
		return "", err
	}
	return dir, nil
}

// DeleteShadow deletes repoID's shadow repo (none is fine).
func (s *Service) DeleteShadow(_ context.Context, repoID string) error {
	dir, err := s.ShadowPath(repoID)
	if err != nil {
		return err
	}
	defer s.lock("shadow:" + repoID)()
	return os.RemoveAll(dir)
}

// GCShadow packs repoID's shadow repo and drops objects no ref reaches any more (those of
// reaped turns), older than an hour so a fetch in progress keeps its own.
func (s *Service) GCShadow(ctx context.Context, repoID string) error {
	dir, err := s.ShadowPath(repoID)
	if err != nil {
		return err
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	defer s.lock("shadow:" + repoID)()
	_, err = runGit(ctx, dir, nil, nil, "gc", "--quiet", "--prune=1.hour.ago")
	return err
}
