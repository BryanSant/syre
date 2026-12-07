package gitutil

import "path/filepath"

const (
	// MetaDir is the dot directory under a workdir root that holds Syre-managed
	// issue worktrees and clones. Names starting with "." are skipped by checkout
	// discovery, so this tree is not reported as a checkout.
	MetaDir = ".syre"
	// IssuesDir is MetaDir's subdirectory of per-issue workdirs.
	IssuesDir = "issues"
	// ClonesDir is MetaDir's subdirectory of bare clones used when a binding has
	// no local checkout.
	ClonesDir = "clones"
	// PipelinesDir is MetaDir's subdirectory of pipeline runs' worktrees, one directory
	// per run, removed when the run ends.
	PipelinesDir = "pipelines"
)

// IssueWorkdir is <root>/.syre/issues/<issueSID>, the parent of that issue's
// per-repo worktrees.
func IssueWorkdir(root, issueSID string) string {
	return filepath.Join(root, MetaDir, IssuesDir, issueSID)
}

// CloneDir is <root>/.syre/clones/<repoName>.
func CloneDir(root, repoName string) string {
	return filepath.Join(root, MetaDir, ClonesDir, repoName)
}

// PipelineWorkdir is <root>/.syre/pipelines/<runSID>, the parent of that pipeline run's
// worktree.
func PipelineWorkdir(root, runSID string) string {
	return filepath.Join(root, MetaDir, PipelinesDir, runSID)
}

// CheckoutsDir is MetaDir's subdirectory of checkouts Syre restored from snapshots (a
// fork's: docs/design/snapshots.md).
const CheckoutsDir = "checkouts"

// CheckoutWorkdir is <root>/.syre/checkouts/<sid>, the parent of the per-repo checkouts
// of a forked chat.
func CheckoutWorkdir(root, sid string) string {
	return filepath.Join(root, MetaDir, CheckoutsDir, sid)
}
