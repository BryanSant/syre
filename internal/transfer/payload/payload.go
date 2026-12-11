// Package payload is the sending end's data of a fleet transfer (SYR-M32P9): a tarball
// of named files that are not git's business (binaries, screenshots, logs; SYR-ZDB03),
// written to a file the sender then streams (encoded per the grant) to the receiver. Git
// state moves through the hub's shadow repos instead (docs/design/snapshots.md).
package payload

import (
	"archive/tar"
	"bufio"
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

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/encoding"
)

// Prepared describes a payload file.
type Prepared struct {
	File           string
	Bytes          int64
	SHA256         string
	Files          int  // tarball entries that are files
	Incompressible bool // almost all file payload bytes are already compressed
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
	var totalFileBytes, incompressibleBytes int64
	sampleBuf := make([]byte, encoding.SampleSize)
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
			var head []byte
			if h.Size > 0 {
				wantHead := min(int64(len(sampleBuf)), h.Size)
				n, rerr := io.ReadFull(src, sampleBuf[:wantHead])
				if rerr != nil {
					src.Close()
					f.Close()
					return Prepared{}, fmt.Errorf("%s changed while it was read: %w", name, rerr)
				}
				head = sampleBuf[:n]
				if _, err := tw.Write(head); err != nil {
					src.Close()
					f.Close()
					return Prepared{}, err
				}
				if rem := h.Size - int64(n); rem > 0 {
					if _, err := io.CopyN(tw, src, rem); err != nil {
						src.Close()
						f.Close()
						return Prepared{}, fmt.Errorf("%s changed while it was read: %w", name, err)
					}
				}
				totalFileBytes += h.Size
				if encoding.Choose(name, head, h.Size) == protocol.TransferEncodingNone {
					incompressibleBytes += h.Size
				}
			}
			src.Close()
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
	p.Incompressible = totalFileBytes > 0 && incompressibleBytes*10 >= totalFileBytes*9
	return p, nil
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
