package gitutil

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

var shaRe = regexp.MustCompile(`^[0-9a-fA-F]{4,64}$`)

// ValidRef reports whether ref can name a branch or tag on a git command line: not empty,
// not an option, no whitespace, no "..", and nothing git refuses in a ref name.
func ValidRef(ref string) bool {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.Contains(ref, "..") || strings.HasSuffix(ref, ".lock") {
		return false
	}
	return !strings.ContainsAny(ref, " \t\r\n~^:?*[\\\x7f") && !strings.Contains(ref, "@{")
}

// ValidSHA reports whether sha is a (possibly abbreviated) hex commit id.
func ValidSHA(sha string) bool { return shaRe.MatchString(sha) }

// ResolveCommit returns the full id of a commit in the repo at repoRoot: sha when it is
// set, else the head of ref. A commit the repo does not have yet is fetched from its
// primary remote (the branches, then the commit by its id). A ref is the remote's branch
// after a fetch, so "main" is the remote's main, not a stale local one; with no remote
// it is the local branch or tag.
func ResolveCommit(ctx context.Context, repoRoot, ref, sha string) (string, error) {
	ref, sha = strings.TrimSpace(ref), strings.TrimSpace(sha)
	verify := func(rev string) string {
		out, err := runGit(ctx, repoRoot, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
		if err != nil {
			return ""
		}
		return out
	}
	remote, _ := primaryRemote(ctx, repoRoot)
	if sha != "" {
		if !ValidSHA(sha) {
			return "", fmt.Errorf("%q is not a commit id", sha)
		}
		if id := verify(sha); id != "" {
			return id, nil
		}
		if remote == "" {
			return "", fmt.Errorf("commit %s is not in %s, and the repo has no remote to fetch it from", sha, repoRoot)
		}
		if _, err := runGit(ctx, repoRoot, "fetch", "--quiet", remote); err != nil {
			return "", fmt.Errorf("fetch %s: %w", remote, err)
		}
		if id := verify(sha); id != "" {
			return id, nil
		}
		// A commit no branch reaches (a merged PR's head on some forges): by its id.
		if len(sha) == 40 || len(sha) == 64 {
			_, fetchErr := runGit(ctx, repoRoot, "fetch", "--quiet", remote, sha)
			if id := verify(sha); id != "" {
				return id, nil
			}
			if fetchErr != nil {
				return "", fmt.Errorf("commit %s is not on %s: %w", sha, remote, fetchErr)
			}
		}
		return "", fmt.Errorf("commit %s is not on %s", sha, remote)
	}
	if !ValidRef(ref) {
		return "", fmt.Errorf("%q is not a branch or tag name", ref)
	}
	var tagsErr error
	if remote != "" {
		if _, err := runGit(ctx, repoRoot, "fetch", "--quiet", remote, "+refs/heads/"+ref+":refs/remotes/"+remote+"/"+ref); err == nil {
			if id := verify("refs/remotes/" + remote + "/" + ref); id != "" {
				return id, nil
			}
		}
		_, tagsErr = runGit(ctx, repoRoot, "fetch", "--quiet", "--tags", remote)
	}
	for _, rev := range []string{"refs/heads/" + ref, "refs/tags/" + ref} {
		if id := verify(rev); id != "" {
			return id, nil
		}
	}
	if tagsErr != nil {
		return "", fmt.Errorf("no branch or tag %q in %s, and fetching %s failed: %w", ref, repoRoot, remote, tagsErr)
	}
	return "", fmt.Errorf("no branch or tag %q in %s", ref, repoRoot)
}
