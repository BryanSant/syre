package checkout

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
)

// symlink makes a symbolic link; tests replace it to see the fallback.
var symlink = os.Symlink

// linkFiles links each of paths into the checkout (see Options for the sources).
func linkFiles(ctx context.Context, o Options, paths []string) ([]protocol.LinkedFile, error) {
	var out []protocol.LinkedFile
	for _, p := range paths {
		lf, err := linkFile(ctx, o, p)
		if err != nil {
			return out, fmt.Errorf("linked %s: %w", p, err)
		}
		out = append(out, lf)
	}
	return out, nil
}

func linkFile(ctx context.Context, o Options, p string) (protocol.LinkedFile, error) {
	tracked, err := gitutil.Tracked(ctx, o.Checkout, p)
	if err != nil {
		return protocol.LinkedFile{}, err
	}
	if tracked {
		return protocol.LinkedFile{}, errors.New("git tracks it; only ignored files are linked (a tracked one would be committed)")
	}
	ignored, err := gitutil.Ignored(ctx, o.Checkout, p)
	if err != nil {
		return protocol.LinkedFile{}, err
	}
	if !ignored {
		return protocol.LinkedFile{}, errors.New("git does not ignore it; add it to the repo's .gitignore so it is never committed")
	}
	dst := filepath.Join(o.Checkout, filepath.FromSlash(p))
	if err := noSymlinkParents(o.Checkout, p); err != nil {
		return protocol.LinkedFile{}, err
	}
	if _, err := os.Lstat(dst); err == nil {
		return protocol.LinkedFile{}, fmt.Errorf("%s exists in the new checkout", dst)
	}
	src, err := linkSource(o, p)
	if err != nil {
		return protocol.LinkedFile{}, err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return protocol.LinkedFile{}, err
	}
	kind, err := link(src, dst)
	if err != nil {
		return protocol.LinkedFile{}, err
	}
	return protocol.LinkedFile{Path: p, Source: src, Kind: kind}, nil
}

// linkSource is the file p links to: the machine's checkout's, else the shared one
// under LinkedDir (made empty when missing).
func linkSource(o Options, p string) (string, error) {
	if o.UserCheckout != "" {
		src := filepath.Join(o.UserCheckout, filepath.FromSlash(p))
		if _, err := os.Stat(src); err == nil {
			return src, nil
		}
	}
	if o.LinkedDir == "" {
		return "", errors.New("the machine has no copy of it and no folder for linked files")
	}
	src := filepath.Join(o.LinkedDir, filepath.FromSlash(p))
	if err := noSymlinkParents(o.LinkedDir, p); err != nil {
		return "", err
	}
	if _, err := os.Stat(src); err == nil {
		return src, nil
	}
	if err := os.MkdirAll(filepath.Dir(src), 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(src, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	if f != nil {
		if err := f.Close(); err != nil {
			return "", err
		}
	}
	return src, nil
}

// noSymlinkParents checks that no directory between dir and its relative path p is a
// symlink, so a link (or a shared file) can't be put outside dir by a link the repo
// carries.
func noSymlinkParents(dir, p string) error {
	parts := strings.Split(p, "/")
	cur := dir
	for _, part := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s goes through the symlink %s", p, cur)
		}
	}
	return nil
}
