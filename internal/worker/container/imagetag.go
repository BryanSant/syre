package container

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"hash"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
)

// imageTag is the local tag of the image a Containerfile builds: a digest of its path,
// its text and what its COPY and ADD instructions take from the build context ctxDir,
// so a changed requirements.txt builds a new image and an unchanged context reuses it.
func imageTag(ctx context.Context, rel string, containerfile []byte, ctxDir string) (string, error) {
	h := sha256.New()
	h.Write([]byte(rel + "\x00"))
	h.Write(containerfile)
	h.Write([]byte{0})
	if err := hashBuildInputs(ctx, h, ctxDir, buildInputs(containerfile)); err != nil {
		return "", err
	}
	return "localhost/syre-hermetic:" + hex.EncodeToString(h.Sum(nil))[:12], nil
}

// buildInputs are the build-context paths a Containerfile's COPY and ADD instructions
// read, as written (wildcards kept): not those copied from another stage (--from), nor
// URLs.
func buildInputs(containerfile []byte) []string {
	text := strings.NewReplacer("\\\r\n", " ", "\\\n", " ").Replace(string(containerfile))
	var out []string
	for line := range strings.Lines(text) {
		f := strings.Fields(line)
		if len(f) < 3 || (!strings.EqualFold(f[0], "COPY") && !strings.EqualFold(f[0], "ADD")) {
			continue
		}
		args, staged := f[1:], false
		for len(args) > 0 && strings.HasPrefix(args[0], "--") {
			staged = staged || strings.HasPrefix(args[0], "--from")
			args = args[1:]
		}
		if staged || len(args) < 2 {
			continue
		}
		if strings.HasPrefix(args[0], "[") {
			var a []string
			if json.Unmarshal([]byte(strings.Join(args, " ")), &a) != nil || len(a) < 2 {
				continue
			}
			args = a
		}
		for _, src := range args[:len(args)-1] {
			if !strings.Contains(src, "://") && !strings.HasPrefix(src, "git@") {
				out = append(out, src)
			}
		}
	}
	return out
}

// hashBuildInputs folds the content of srcs (context-relative, wildcards allowed) into h:
// in a git checkout the index's blob of each tracked file under them and the bytes of
// each modified or untracked one (ignored files are not), else every file under them.
func hashBuildInputs(ctx context.Context, h hash.Hash, ctxDir string, srcs []string) error {
	var specs []string
	for _, s := range srcs {
		s = filepath.ToSlash(filepath.Clean(strings.TrimPrefix(filepath.ToSlash(s), "/")))
		if s != ".." && !strings.HasPrefix(s, "../") {
			specs = append(specs, s)
		}
	}
	if len(specs) == 0 {
		return nil
	}
	tracked, err := gitFiles(ctx, ctxDir, append([]string{"ls-files", "-s", "-z", "--"}, specs...))
	if err != nil {
		return hashTree(h, ctxDir, specs)
	}
	h.Write(tracked)
	changed, err := gitFiles(ctx, ctxDir, append([]string{"ls-files", "-m", "-o", "--exclude-standard", "-z", "--"}, specs...))
	if err != nil {
		return err
	}
	for p := range bytes.SplitSeq(changed, []byte{0}) {
		if len(p) == 0 {
			continue
		}
		h.Write(p)
		h.Write([]byte{0})
		b, err := os.ReadFile(filepath.Join(ctxDir, filepath.FromSlash(string(p))))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		h.Write(b) // a deleted file adds its path alone
	}
	return nil
}

var gitFiles = func(ctx context.Context, dir string, args []string) ([]byte, error) {
	c, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := executil.CommandContext(c, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	return cmd.Output()
}

// hashTree folds every file under specs (outside a git checkout) into h, path first.
func hashTree(h hash.Hash, ctxDir string, specs []string) error {
	for _, s := range specs {
		matches, err := filepath.Glob(filepath.Join(ctxDir, filepath.FromSlash(s)))
		if err != nil {
			return err
		}
		for _, m := range matches {
			err := filepath.WalkDir(m, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() {
					if d.Name() == ".git" {
						return filepath.SkipDir
					}
					return nil
				}
				rel, _ := filepath.Rel(ctxDir, p) //nolint:errcheck // p is under ctxDir
				b, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				h.Write([]byte(filepath.ToSlash(rel) + "\x00"))
				h.Write(b)
				return nil
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}
