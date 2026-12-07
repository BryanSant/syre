package gitutil

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// The layout of what Syre keeps under a machine's work root (docs/design/checkouts.md).
// Names starting with "." are skipped by checkout discovery, so none of it is reported
// as one of the user's checkouts.
const (
	// MetaDir is the dot directory under a work root that holds everything Syre manages.
	MetaDir = ".syre"
	// CheckoutsDir holds the working checkouts: <root>/.syre/checkouts/<sid>/<repo>, one
	// directory per issue, task or forked chat (its sid) with one checkout per repo.
	CheckoutsDir = "checkouts"
	// ClonesDir holds the machine's clone of each repo it has no checkout of:
	// <root>/.syre/clones/<repo id>. Checkouts of such a repo are cloned from it. Keyed by
	// the hub's repo id, not the name: two projects may each have a repo named "api".
	ClonesDir = "clones"
	// LinkedDir holds the files a repo's .syre/checkout.toml links into its checkouts
	// when the machine has no checkout of the repo to take them from:
	// <root>/.syre/linked/<repo id>/<path>.
	LinkedDir = "linked"
	// PipelinesDir holds pipeline runs' checkouts, one directory per run, removed when
	// the run ends: <root>/.syre/pipelines/<run sid>/<repo>.
	PipelinesDir = "pipelines"
)

// CheckoutWorkdir is <root>/.syre/checkouts/<sid>, the parent of the per-repo checkouts
// of an issue, a task or a forked chat.
func CheckoutWorkdir(root, sid string) string {
	return filepath.Join(root, MetaDir, CheckoutsDir, sid)
}

// CheckoutPath is <root>/.syre/checkouts/<sid>/<repo>.
func CheckoutPath(root, sid, repo string) string {
	return filepath.Join(CheckoutWorkdir(root, sid), repo)
}

// CloneDir is <root>/.syre/clones/<repo id>.
func CloneDir(root, repoID string) string {
	return filepath.Join(root, MetaDir, ClonesDir, repoID)
}

// LinkedSourceDir is <root>/.syre/linked/<repo id>, where a repo's linked files live
// when the machine has no checkout of it.
func LinkedSourceDir(root, repoID string) string {
	return filepath.Join(root, MetaDir, LinkedDir, repoID)
}

// RepoDirKey is the directory name a repo's clone and linked files go under: its hub id,
// which must be one path segment.
func RepoDirKey(repoID string) (string, error) {
	id := strings.TrimSpace(repoID)
	if id == "" {
		return "", errors.New("no repo id")
	}
	if err := ValidatePathSegment(id); err != nil {
		return "", fmt.Errorf("repo id %q: %w", repoID, err)
	}
	return id, nil
}

// PipelineWorkdir is <root>/.syre/pipelines/<runSID>, the parent of that pipeline run's
// checkout.
func PipelineWorkdir(root, runSID string) string {
	return filepath.Join(root, MetaDir, PipelinesDir, runSID)
}

// CheckoutLayout is where a path sits in the layout: the work root, the kind of
// directory (CheckoutsDir or PipelinesDir), the sid and the repo of the checkout.
type CheckoutLayout struct {
	Root, Kind, SID, Repo string
}

// SplitCheckoutPath reports whether p is a checkout's own directory in the layout,
// <root>/.syre/{checkouts,pipelines}/<sid>/<repo> (lexically; nothing is read), and
// where. A path inside a checkout is not one.
func SplitCheckoutPath(p string) (CheckoutLayout, bool) {
	if strings.TrimSpace(p) == "" {
		return CheckoutLayout{}, false
	}
	p = filepath.Clean(p)
	repo := filepath.Base(p)
	sidDir := filepath.Dir(p)
	sid := filepath.Base(sidDir)
	kindDir := filepath.Dir(sidDir)
	kind := filepath.Base(kindDir)
	metaDir := filepath.Dir(kindDir)
	if filepath.Base(metaDir) != MetaDir || (kind != CheckoutsDir && kind != PipelinesDir) {
		return CheckoutLayout{}, false
	}
	if ValidatePathSegment(sid) != nil || ValidatePathSegment(repo) != nil {
		return CheckoutLayout{}, false
	}
	return CheckoutLayout{Root: filepath.Dir(metaDir), Kind: kind, SID: sid, Repo: repo}, true
}
