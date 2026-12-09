package githost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
)

// Mirrors of the hub's hosted repos (docs/design/githost.md, "Mirrors"). The hub sends
// githost.mirror after each push: the refs the mirror must have and, when it lacks
// objects, a bundle of them in its blob store. syred downloads the bundle over its link,
// checks and unbundles it into a bare repository under <state dir>/mirrors, moves every
// ref in one transaction (refs the hub no longer has are deleted) and answers
// githost.mirror.synced with the refs it now has. A mirror that lacks what an
// incremental bundle assumed says so (Missing), and the hub sends everything.

// MirrorsDir is the mirrors' directory under syred's state directory.
const MirrorsDir = "mirrors"

// mirrorDirRe is a mirror's place under the mirrors directory: the hub's layout,
// "<project sid>/<repo sid>.git".
var mirrorDirRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}/[A-Za-z0-9_-]{1,64}\.git$`)

// syncIDRe is a sync's id (the hub's UUID): it names the bundle's temp file, so it must
// stay one path element.
var syncIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// objectRe is an object name (SHA-1 or SHA-256).
var objectRe = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// Mirror brings the mirror p names to p's refs and reports how it ended. root is the
// mirrors directory; download fetches a blob of the hub's into a file for scope.
func Mirror(ctx context.Context, root string, p protocol.GitMirror, download func(ctx context.Context, scope, digest, dst string) (int64, error)) protocol.GitMirrorSynced {
	res := protocol.GitMirrorSynced{SyncID: p.SyncID, RepoID: p.RepoID}
	fail := func(missing bool, format string, args ...any) protocol.GitMirrorSynced {
		res.Missing, res.Error, res.At = missing, fmt.Sprintf(format, args...), time.Now().UTC()
		return res
	}
	if !mirrorDirRe.MatchString(p.Dir) {
		return fail(false, "invalid mirror directory %q", p.Dir)
	}
	if !syncIDRe.MatchString(p.SyncID) {
		return fail(false, "invalid sync id %q", p.SyncID)
	}
	for ref, sha := range p.Refs {
		if !strings.HasPrefix(ref, "refs/") || strings.ContainsAny(ref, " \t\r\n\x00") || !objectRe.MatchString(sha) {
			return fail(false, "invalid ref %q %q", ref, sha)
		}
	}
	dir := filepath.Join(root, filepath.FromSlash(p.Dir))
	res.Path = dir
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
			return fail(false, "create %s: %v", filepath.Dir(dir), err)
		}
		if _, err := git(ctx, "", nil, "init", "--bare", "--quiet", dir); err != nil {
			return fail(false, "%v", err)
		}
	} else if err != nil {
		return fail(false, "%v", err)
	}
	if p.Bundle != nil {
		tmp := filepath.Join(root, ".tmp")
		if err := os.MkdirAll(tmp, 0o700); err != nil {
			return fail(false, "%v", err)
		}
		file := filepath.Join(tmp, p.SyncID+".bundle")
		defer func() { _ = os.Remove(file) }() // unbundled (or useless) by then
		if _, err := download(ctx, p.SyncID, p.Bundle.Digest, file); err != nil {
			return fail(false, "download the bundle: %v", err)
		}
		if _, err := git(ctx, dir, nil, "bundle", "verify", file); err != nil {
			// The bundle is incremental against refs this mirror confirmed: it lacks them.
			return fail(strings.Contains(err.Error(), "prerequisite"), "%v", err)
		}
		if _, err := git(ctx, dir, nil, "bundle", "unbundle", file); err != nil {
			return fail(false, "%v", err)
		}
	}
	// Every object the refs name must be here before any ref moves.
	if missing, err := absent(ctx, dir, p.Refs); err != nil {
		return fail(false, "%v", err)
	} else if len(missing) > 0 {
		return fail(true, "the mirror lacks %d of the objects its refs name", len(missing))
	}
	have, err := refs(ctx, dir)
	if err != nil {
		return fail(false, "%v", err)
	}
	var script bytes.Buffer
	names := make([]string, 0, len(p.Refs))
	for ref := range p.Refs {
		names = append(names, ref)
	}
	sort.Strings(names)
	for _, ref := range names {
		if have[ref] != p.Refs[ref] {
			fmt.Fprintf(&script, "update %s %s\n", ref, p.Refs[ref])
		}
	}
	for ref := range have {
		if _, ok := p.Refs[ref]; !ok {
			fmt.Fprintf(&script, "delete %s\n", ref)
		}
	}
	if script.Len() > 0 {
		// One transaction: every ref moves, or none does.
		if _, err := git(ctx, dir, &script, "update-ref", "--stdin"); err != nil {
			return fail(false, "%v", err)
		}
	}
	if p.Head != "" {
		if _, err := git(ctx, dir, nil, "symbolic-ref", "HEAD", "refs/heads/"+p.Head); err != nil {
			return fail(false, "%v", err)
		}
	}
	after, err := refs(ctx, dir)
	if err != nil {
		return fail(false, "%v", err)
	}
	res.Refs, res.At = after, time.Now().UTC()
	return res
}

// absent lists the objects of want the repository dir lacks.
func absent(ctx context.Context, dir string, want map[string]string) ([]string, error) {
	if len(want) == 0 {
		return nil, nil
	}
	var in bytes.Buffer
	for _, sha := range want {
		in.WriteString(sha + "\n")
	}
	out, err := git(ctx, dir, &in, "cat-file", "--batch-check=%(objectname)")
	if err != nil {
		return nil, err
	}
	var missing []string
	for line := range strings.SplitSeq(out, "\n") {
		if obj, ok := strings.CutSuffix(strings.TrimSpace(line), " missing"); ok {
			missing = append(missing, obj)
		}
	}
	return missing, nil
}

// refs reads every ref of the repository dir.
func refs(ctx context.Context, dir string) (map[string]string, error) {
	out, err := git(ctx, dir, nil, "for-each-ref", "--format=%(objectname) %(refname)")
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		if obj, name, ok := strings.Cut(strings.TrimSpace(line), " "); ok && name != "" {
			m[name] = obj
		}
	}
	return m, nil
}

// git runs git in dir ("" for none) with stdin (nil: none), never prompting, and
// returns its trimmed output.
func git(ctx context.Context, dir string, stdin *bytes.Buffer, args ...string) (string, error) {
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := executil.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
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
