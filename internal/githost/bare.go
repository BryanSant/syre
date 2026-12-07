package githost

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/BryanSant/syre/internal/executil"
)

// Bare repositories and bundles: what creating a hosted repo, a mirror's sync and
// `syre backup` / `syre restore` do to a repository on disk.

// InitBare makes the bare repository dir with branch as its HEAD, configured as every
// hosted repo is: every ref update logged (the hub may be the only copy: git reflog
// recovers a forced push), pushed objects checked, and no automatic gc.
func InitBare(ctx context.Context, dir, branch string) error {
	if _, err := runGit(ctx, "", nil, nil, "init", "--bare", "--quiet", "--initial-branch="+branch, dir); err != nil {
		return err
	}
	for _, kv := range [][2]string{{"core.logAllRefUpdates", "always"}, {"receive.fsckObjects", "true"}, {"gc.auto", "0"}} {
		if _, err := runGit(ctx, dir, nil, nil, "config", kv[0], kv[1]); err != nil {
			return err
		}
	}
	return nil
}

// WriteBundle writes a bundle of every ref of the bare repository dir to file, without
// the objects reachable from have (commits the receiver has: an incremental bundle). It
// reports false, writing nothing, when there is nothing to bundle (no refs, or the
// receiver has everything); the receiver then only moves its refs.
func WriteBundle(ctx context.Context, dir, file string, have []string) (bool, error) {
	refs, err := snapshot(ctx, dir)
	if err != nil {
		return false, err
	}
	if len(refs) == 0 {
		return false, nil
	}
	have, err = present(ctx, dir, have)
	if err != nil {
		return false, err
	}
	if len(have) > 0 {
		// Nothing new: every ref's object is one the receiver has, or reachable from one.
		var revs bytes.Buffer
		for _, h := range have {
			revs.WriteString("^" + h + "\n")
		}
		out, err := runGit(ctx, dir, nil, &revs, "rev-list", "--objects", "--max-count=1", "--all", "--stdin")
		if err != nil {
			return false, err
		}
		if out == "" {
			return false, nil
		}
	}
	var revs bytes.Buffer
	for _, h := range have {
		revs.WriteString("^" + h + "\n")
	}
	if _, err := runGit(ctx, dir, nil, &revs, "bundle", "create", "--quiet", file, "--all", "--stdin"); err != nil {
		_ = os.Remove(file) // a half-written bundle is no bundle
		return false, err
	}
	return true, nil
}

// present keeps the objects of shas that the repository dir has.
func present(ctx context.Context, dir string, shas []string) ([]string, error) {
	if len(shas) == 0 {
		return nil, nil
	}
	in := bytes.NewBufferString(strings.Join(shas, "\n") + "\n")
	out, err := runGit(ctx, dir, nil, in, "cat-file", "--batch-check=%(objectname)")
	if err != nil {
		return nil, err
	}
	var keep []string
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasSuffix(line, " missing") {
			keep = append(keep, line)
		}
	}
	return keep, nil
}

// FetchBundle fetches every ref of the bundle file into the bare repository dir (ref for
// ref, as a mirror), and points HEAD at branch when it is set.
func FetchBundle(ctx context.Context, dir, file, branch string) error {
	if _, err := runGit(ctx, dir, nil, nil, "fetch", "--quiet", "--no-write-fetch-head", file, "+refs/*:refs/*"); err != nil {
		return err
	}
	if branch != "" {
		if _, err := runGit(ctx, dir, nil, nil, "symbolic-ref", "HEAD", "refs/heads/"+branch); err != nil {
			return err
		}
	}
	return nil
}

// BundleHeads lists the refs a bundle file carries (ref name → object).
func BundleHeads(ctx context.Context, file string) (Refs, error) {
	out, err := runGit(ctx, "", nil, nil, "bundle", "list-heads", file)
	if err != nil {
		return nil, err
	}
	refs := Refs{}
	for line := range strings.SplitSeq(out, "\n") {
		if obj, name, ok := strings.Cut(strings.TrimSpace(line), " "); ok && name != "" {
			refs[name] = obj
		}
	}
	return refs, nil
}

// Head is the bare repository dir's HEAD branch.
func Head(ctx context.Context, dir string) (string, error) {
	return runGit(ctx, dir, nil, nil, "symbolic-ref", "--quiet", "--short", "HEAD")
}

// snapshot reads every ref of the repository dir.
func snapshot(ctx context.Context, dir string) (Refs, error) {
	out, err := runGit(ctx, dir, nil, nil, "for-each-ref", "--format=%(objectname) %(refname)")
	if err != nil {
		return nil, err
	}
	refs := Refs{}
	for line := range strings.SplitSeq(out, "\n") {
		obj, name, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok && name != "" {
			refs[name] = obj
		}
	}
	return refs, nil
}

// ReadRefs reads every ref of the repository dir.
func ReadRefs(ctx context.Context, dir string) (Refs, error) { return snapshot(ctx, dir) }

// runGit runs git in dir ("" for none) with extra environment and stdin (nil: none) and
// returns its trimmed output.
func runGit(ctx context.Context, dir string, env []string, stdin *bytes.Buffer, args ...string) (string, error) {
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := executil.CommandContext(ctx, "git", args...)
	cmd.Env = gitEnv(env)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}
