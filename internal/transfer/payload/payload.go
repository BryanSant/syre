// Package payload is the sending end's data of a fleet transfer (SYR-M32P9): a git
// bundle of a repo's refs, or a tarball of a work tree's files, written to a file the
// sender then streams (encoded per the grant) to the receiver. It also pushes and
// fetches a transfer's refs through a remote both machines share.
package payload

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"path/filepath"
	"sort"
	"strings"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
)

// Prepared describes a payload file.
type Prepared struct {
	File      string
	Bytes     int64
	SHA256    string
	Files     int               // tarball entries that are files
	Refs      map[string]string // bundle: ref -> commit
	Repo      string            // repository root
	RemoteURL string            // normalized primary remote ("" when none)
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := executil.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return strings.TrimRight(stdout.String(), "\r\n"), nil
}

// RepoRoot is the top level of the repository holding dir.
func RepoRoot(ctx context.Context, dir string) (string, error) {
	out, err := git(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return filepath.FromSlash(strings.TrimSpace(out)), nil
}

// Remotes maps each remote name of repo to its normalized URL.
func Remotes(ctx context.Context, repo string) map[string]string {
	out, err := git(ctx, repo, "remote")
	if err != nil {
		return nil
	}
	m := map[string]string{}
	for _, name := range strings.Fields(out) {
		if u, err := git(ctx, repo, "remote", "get-url", name); err == nil {
			if n := gitutil.NormalizeRemoteURL(u); n != "" {
				m[name] = n
			}
		}
	}
	return m
}

// primaryRemote is origin's URL, else the first remote's (normalized).
func primaryRemote(ctx context.Context, repo string) string {
	rs := Remotes(ctx, repo)
	if u := rs["origin"]; u != "" {
		return u
	}
	names := make([]string, 0, len(rs))
	for n := range rs {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) > 0 {
		return rs[names[0]]
	}
	return ""
}

// remoteNamed is the name of repo's remote whose normalized URL is url.
func remoteNamed(ctx context.Context, repo, url string) (string, error) {
	want := gitutil.NormalizeRemoteURL(url)
	rs := Remotes(ctx, repo)
	names := make([]string, 0, len(rs))
	for n := range rs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if rs[n] == want && want != "" {
			return n, nil
		}
	}
	return "", fmt.Errorf("%s has no remote %s", repo, url)
}

// ResolveRefs turns names ("main", "refs/heads/main", "HEAD") into full ref names and
// their commits; no names means the checked-out branch.
func ResolveRefs(ctx context.Context, repo string, names []string) (map[string]string, error) {
	if len(names) == 0 {
		b, err := git(ctx, repo, "symbolic-ref", "-q", "HEAD")
		if err != nil || b == "" {
			return nil, errors.New("HEAD is detached: name the refs to send")
		}
		names = []string{b}
	}
	refs := map[string]string{}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" || strings.HasPrefix(n, "-") {
			return nil, fmt.Errorf("invalid ref %q", n)
		}
		full, err := git(ctx, repo, "rev-parse", "--symbolic-full-name", n)
		if err != nil || !strings.HasPrefix(full, "refs/") {
			return nil, fmt.Errorf("%s is not a branch or tag of %s", n, repo)
		}
		sha, err := git(ctx, repo, "rev-parse", "--verify", "-q", full+"^{commit}")
		if err != nil || sha == "" {
			return nil, fmt.Errorf("%s does not name a commit", n)
		}
		refs[full] = sha
	}
	return refs, nil
}

// Bundle writes a full git bundle of repo's refs to out.
func Bundle(ctx context.Context, repo string, refs []string, out string) (Prepared, error) {
	root, err := RepoRoot(ctx, repo)
	if err != nil {
		return Prepared{}, err
	}
	resolved, err := ResolveRefs(ctx, root, refs)
	if err != nil {
		return Prepared{}, err
	}
	names := make([]string, 0, len(resolved))
	for r := range resolved {
		names = append(names, r)
	}
	sort.Strings(names)
	abs, err := filepath.Abs(out)
	if err != nil {
		return Prepared{}, err
	}
	if _, err := git(ctx, root, append([]string{"bundle", "create", "-q", abs}, names...)...); err != nil {
		return Prepared{}, err
	}
	p, err := describe(abs)
	if err != nil {
		return Prepared{}, err
	}
	p.Refs, p.Repo, p.RemoteURL = resolved, root, primaryRemote(ctx, root)
	return p, nil
}

// Tarball writes a tar of dir's files to out: in a git work tree, the tracked and
// untracked files that are not ignored (so build output and dependencies stay behind);
// elsewhere, every file. Regular files keep their mode; symlinks stay symlinks.
func Tarball(ctx context.Context, dir, out string) (Prepared, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return Prepared{}, err
	}
	names, err := listFiles(ctx, dir)
	if err != nil {
		return Prepared{}, err
	}
	p, err := writeTarEntries(dir, names, out)
	if err != nil {
		return Prepared{}, err
	}
	if root, err := RepoRoot(ctx, dir); err == nil {
		p.Repo, p.RemoteURL = root, primaryRemote(ctx, root)
	}
	return p, nil
}

// Files writes a tar of explicit relative paths (files or directories) under baseDir to out.
// Every requested path must stay inside baseDir (no absolute paths or ".." traversal).
func Files(ctx context.Context, baseDir string, relPaths []string, out string) (Prepared, error) {
	if len(relPaths) == 0 {
		return Prepared{}, errors.New("files transfer requires at least one relative path")
	}
	baseDir, err := filepath.Abs(baseDir)
	if err != nil {
		return Prepared{}, err
	}
	seen := make(map[string]struct{}, len(relPaths))
	var names []string
	add := func(rel string) {
		rel = filepath.ToSlash(filepath.Clean(rel))
		if _, ok := seen[rel]; !ok {
			seen[rel] = struct{}{}
			names = append(names, rel)
		}
	}
	for _, raw := range relPaths {
		if ctx.Err() != nil {
			return Prepared{}, ctx.Err()
		}
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) || filepath.VolumeName(p) != "" {
			return Prepared{}, fmt.Errorf("file path %q must be relative to base dir", raw)
		}
		cleaned := filepath.Clean(p)
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			return Prepared{}, fmt.Errorf("file path %q escapes base dir", raw)
		}
		full := filepath.Join(baseDir, cleaned)
		fi, err := os.Lstat(full)
		if err != nil {
			return Prepared{}, fmt.Errorf("stat %q: %w", raw, err)
		}
		if fi.IsDir() {
			err = filepath.WalkDir(full, func(cur string, d fs.DirEntry, werr error) error {
				if werr != nil {
					return werr
				}
				if d.IsDir() {
					if d.Name() == ".git" {
						return filepath.SkipDir
					}
					return nil
				}
				rel, rerr := filepath.Rel(baseDir, cur)
				if rerr != nil {
					return rerr
				}
				add(rel)
				return nil
			})
			if err != nil {
				return Prepared{}, err
			}
			continue
		}
		add(cleaned)
	}
	if len(names) == 0 {
		return Prepared{}, errors.New("files transfer matched no files")
	}
	sort.Strings(names)
	return writeTarEntries(baseDir, names, out)
}

func writeTarEntries(dir string, names []string, out string) (Prepared, error) {
	f, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return Prepared{}, err
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	tw := tar.NewWriter(bw)
	files := 0
	for _, name := range names {
		full := filepath.Join(dir, filepath.FromSlash(name))
		fi, err := os.Lstat(full)
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted in the work tree but still in the index
		}
		if err != nil {
			f.Close()
			return Prepared{}, err
		}
		var link string
		switch {
		case fi.Mode().IsRegular():
		case fi.Mode()&fs.ModeSymlink != 0:
			if link, err = os.Readlink(full); err != nil {
				f.Close()
				return Prepared{}, err
			}
			link = filepath.ToSlash(link)
		default:
			continue // sockets, devices, nested repos' dirs
		}
		h, err := tar.FileInfoHeader(fi, link)
		if err != nil {
			f.Close()
			return Prepared{}, err
		}
		h.Name = name
		h.Uname, h.Gname, h.Uid, h.Gid = "", "", 0, 0
		h.Format = tar.FormatPAX
		if err := tw.WriteHeader(h); err != nil {
			f.Close()
			return Prepared{}, err
		}
		if fi.Mode().IsRegular() {
			src, err := os.Open(full)
			if err != nil {
				f.Close()
				return Prepared{}, err
			}
			_, err = io.CopyN(tw, src, h.Size)
			src.Close()
			if err != nil {
				f.Close()
				return Prepared{}, fmt.Errorf("%s changed while it was read: %w", name, err)
			}
			files++
		}
	}
	err = errors.Join(tw.Close(), bw.Flush(), f.Close())
	if err != nil {
		return Prepared{}, err
	}
	p, err := describe(out)
	if err != nil {
		return Prepared{}, err
	}
	p.Files = files
	return p, nil
}

// listFiles is the slash-separated relative names of the files to tar, sorted.
func listFiles(ctx context.Context, dir string) ([]string, error) {
	if _, err := git(ctx, dir, "rev-parse", "--is-inside-work-tree"); err == nil {
		out, err := git(ctx, dir, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
		if err != nil {
			return nil, err
		}
		var names []string
		for _, n := range strings.Split(out, "\x00") {
			if n != "" {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		return compact(names), nil
	}
	var names []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		names = append(names, filepath.ToSlash(rel))
		return nil
	})
	sort.Strings(names)
	return names, err
}

func compact(s []string) []string {
	out := s[:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// describe sizes and hashes file.
func describe(file string) (Prepared, error) {
	f, err := os.Open(file)
	if err != nil {
		return Prepared{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return Prepared{}, err
	}
	return Prepared{File: file, Bytes: n, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

// --- the shared-remote path --------------------------------------------------------

// remoteRef is where ref goes for transferID: refs/syre/transfer/<id>/heads/main.
func remoteRef(transferID, ref string) string {
	return protocol.TransferRemoteRefPrefix + transferID + "/" + strings.TrimPrefix(ref, "refs/")
}

// Push pushes refs (ref -> commit) of repo to its remote with URL remoteURL under the
// transfer's namespace, and returns the pushed names and commits.
func Push(ctx context.Context, repo, remoteURL, transferID string, refs map[string]string) (map[string]string, error) {
	remote, err := remoteNamed(ctx, repo, remoteURL)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	args := []string{"push", "-q", "--no-verify", remote}
	for ref, sha := range refs {
		dst := remoteRef(transferID, ref)
		args = append(args, sha+":"+dst)
		out[dst] = sha
	}
	if _, err := git(ctx, repo, args...); err != nil {
		return nil, err
	}
	return out, nil
}

// Cleanup deletes the transfer's refs from repo's remote (best effort).
func Cleanup(ctx context.Context, repo, remoteURL, transferID string, refs map[string]string) error {
	remote, err := remoteNamed(ctx, repo, remoteURL)
	if err != nil {
		return err
	}
	args := []string{"push", "-q", "--no-verify", remote}
	for ref := range refs {
		args = append(args, ":"+remoteRef(transferID, ref))
	}
	_, err = git(ctx, repo, args...)
	return err
}

// Fetch fetches the transfer's refs from repo's remote with URL remoteURL into the same
// names in repo, and checks they are exactly want (pushed name -> commit).
func Fetch(ctx context.Context, repo, remoteURL, transferID string, want map[string]string) (map[string]string, error) {
	remote, err := remoteNamed(ctx, repo, remoteURL)
	if err != nil {
		return nil, err
	}
	ns := protocol.TransferRemoteRefPrefix + transferID + "/"
	for ref := range want {
		if !strings.HasPrefix(ref, ns) {
			return nil, fmt.Errorf("ref %s is outside the transfer", ref)
		}
	}
	if _, err := git(ctx, repo, "fetch", "-q", "--no-tags", "--no-write-fetch-head", remote, "+"+ns+"*:"+ns+"*"); err != nil {
		return nil, err
	}
	got := map[string]string{}
	for ref, sha := range want {
		have, err := git(ctx, repo, "rev-parse", "--verify", "-q", ref+"^{commit}")
		if err != nil || have != sha {
			return nil, fmt.Errorf("fetched %s is %q, the sender pushed %s", ref, have, sha)
		}
		got[ref] = have
	}
	return got, nil
}
