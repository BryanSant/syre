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
