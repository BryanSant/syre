// Package stage is the receiving end of one fleet transfer (SYR-M32P9,
// docs/design/transfer-channel.md): it decodes the stream with the grant's encoding and
// byte cap, writes it under the grant's staging name in the receiver's own staging dir,
// verifies it (git bundle verify, or a tarball whose entries are all safe), and records
// a receipt. Nothing is moved into place until Commit, which the hub asks for only once
// the sender's checksum matches the receipt's.
//
// The same code serves both paths: syred receive (the forced command sshd runs for a
// peer's key, direct path) and the daemon's relay sink (chunks from the hub).
package stage

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/encoding"
	"github.com/BryanSant/syre/internal/transferkey"
)

// DirName is the staging dir under a daemon's state dir.
const DirName = "transfer-staging"

// freeMargin is kept free on top of a grant's max_bytes: a transfer that would leave
// less than this on the disk is refused.
const freeMargin = 256 << 20

// Errors the receiver fails a transfer with (besides encoding.ErrTooLarge/ErrCorrupt
// and transferkey's grant errors).
var (
	ErrNoSpace   = errors.New("not enough free disk space for the transfer")
	ErrBadBundle = errors.New("the bundle does not verify")
	ErrBadTar    = errors.New("the worktree tarball is not acceptable")
	ErrMismatch  = errors.New("the staged data does not match the sender's checksum")
	ErrNotStaged = errors.New("nothing is staged under that name")
)

// Dir is the staging dir of the daemon whose state dir is stateDir.
func Dir(stateDir string) string { return filepath.Join(stateDir, DirName) }

// Paths of one staged transfer: the data while it is written and before Commit, the
// receipt, and the data once committed.
func partialPath(stateDir, dest string) string { return filepath.Join(Dir(stateDir), dest+".partial") }
func receiptPath(stateDir, dest string) string {
	return filepath.Join(Dir(stateDir), dest+".receipt.json")
}

// ReadyPath is where Commit puts dest's data.
func ReadyPath(stateDir, dest string) string { return filepath.Join(Dir(stateDir), dest) }

// freeBytesFn reports the free bytes of the disk holding dir (tests replace it).
var freeBytesFn = freeBytes

// CheckSpace fails with ErrNoSpace unless the disk holding stateDir's staging dir has
// room for maxBytes plus a margin.
func CheckSpace(stateDir string, maxBytes int64) (uint64, error) {
	dir := Dir(stateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, err
	}
	free, err := freeBytesFn(dir)
	if err != nil {
		return 0, fmt.Errorf("free space of %s: %w", dir, err)
	}
	if maxBytes < 0 || free < uint64(maxBytes)+freeMargin {
		return free, fmt.Errorf("%w: %d bytes free, the transfer may need %d", ErrNoSpace, free, maxBytes)
	}
	return free, nil
}

// Receive decodes r with g's encoding (at most g.MaxBytes decoded, the encoded stream
// capped too), stages it as g.Dest, verifies it and writes its receipt. On any error
// nothing is left staged. g must already be verified and spent.
func Receive(ctx context.Context, stateDir string, g protocol.TransferGrant, path string, r io.Reader) (protocol.TransferReceipt, error) {
	rec := protocol.TransferReceipt{TransferID: g.TransferID, Kind: g.Kind, Encoding: g.Encoding, Dest: g.Dest, Path: path}
	if !transferkey.ValidDest(g.Dest) {
		return rec, transferkey.ErrMalformed
	}
	if _, err := CheckSpace(stateDir, g.MaxBytes); err != nil {
		return rec, err
	}
	part := partialPath(stateDir, g.Dest)
	f, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return rec, fmt.Errorf("%w: %s is already staged", transferkey.ErrUsed, g.Dest)
		}
		return rec, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
			_ = os.Remove(part)
			_ = os.Remove(receiptPath(stateDir, g.Dest))
		}
	}()
	wire := &countingReader{r: r}
	dec, err := encoding.NewReader(wire, g.Encoding, g.MaxBytes)
	if err != nil {
		return rec, err
	}
	defer dec.Close()
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, sum), dec)
	rec.EncodedBytes, rec.DecodedBytes = wire.n, n
	if err != nil {
		return rec, err
	}
	if err := ctx.Err(); err != nil {
		return rec, err
	}
	if err := f.Sync(); err != nil {
		return rec, err
	}
	if err := f.Close(); err != nil {
		return rec, err
	}
	rec.SHA256 = hex.EncodeToString(sum.Sum(nil))
	switch g.Kind {
	case protocol.TransferKindBundle:
		err = VerifyBundle(ctx, part)
	case protocol.TransferKindWorktree, protocol.TransferKindFiles:
		_, err = VerifyTar(part)
	default:
		err = transferkey.ErrMalformed
	}
	if err != nil {
		return rec, err
	}
	rec.OK = true
	rec.StagedAt = time.Now().UTC()
	b, err := json.Marshal(rec)
	if err != nil {
		return rec, err
	}
	if err := os.WriteFile(receiptPath(stateDir, g.Dest), b, 0o600); err != nil {
		return rec, err
	}
	ok = true
	return rec, nil
}

// Commit moves dest's staged data into place (ReadyPath) once the sender's checksum
// matches the receipt; a mismatch discards it. It returns the ready path.
func Commit(stateDir, dest, wantSHA256 string) (string, error) {
	if !transferkey.ValidDest(dest) {
		return "", transferkey.ErrMalformed
	}
	b, err := os.ReadFile(receiptPath(stateDir, dest))
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrNotStaged
	}
	if err != nil {
		return "", err
	}
	var rec protocol.TransferReceipt
	if err := json.Unmarshal(b, &rec); err != nil || !rec.OK {
		return "", ErrNotStaged
	}
	if wantSHA256 == "" || !strings.EqualFold(rec.SHA256, wantSHA256) {
		Discard(stateDir, dest)
		return "", ErrMismatch
	}
	ready := ReadyPath(stateDir, dest)
	if err := os.Rename(partialPath(stateDir, dest), ready); err != nil {
		return "", err
	}
	return ready, nil
}

// Discard removes whatever is staged under dest.
func Discard(stateDir, dest string) {
	if !transferkey.ValidDest(dest) {
		return
	}
	_ = os.Remove(partialPath(stateDir, dest))
	_ = os.Remove(receiptPath(stateDir, dest))
}

// Prune removes uncommitted staged data older than maxAge (an interrupted or never
// committed transfer).
func Prune(stateDir string, maxAge time.Duration) {
	ents, err := os.ReadDir(Dir(stateDir))
	if err != nil {
		return
	}
	for _, e := range ents {
		n := e.Name()
		if !strings.HasSuffix(n, ".partial") && !strings.HasSuffix(n, ".receipt.json") && !strings.HasPrefix(n, ".verify-") {
			continue
		}
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > maxAge {
			_ = os.RemoveAll(filepath.Join(Dir(stateDir), n))
		}
	}
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// VerifyBundle runs `git bundle verify` on the bundle at file, in a throwaway empty
// repository next to it (verify needs one; a full bundle has no prerequisites).
func VerifyBundle(ctx context.Context, file string) error {
	tmp, err := os.MkdirTemp(filepath.Dir(file), ".verify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if out, err := gitCmd(ctx, tmp, "init", "-q", "--bare").CombinedOutput(); err != nil {
		return fmt.Errorf("git init: %w: %s", err, strings.TrimSpace(string(out)))
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	if out, err := gitCmd(ctx, tmp, "bundle", "verify", "-q", abs).CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", ErrBadBundle, strings.TrimSpace(string(out)))
	}
	// verify checks the header and prerequisites only; unbundling runs index-pack,
	// which checks every object of the pack, and must yield at least one ref.
	out, err := gitCmd(ctx, tmp, "bundle", "unbundle", abs).Output()
	if err != nil || len(strings.TrimSpace(string(out))) == 0 {
		return fmt.Errorf("%w: its pack does not unpack", ErrBadBundle)
	}
	return nil
}

// gitCmd runs git in dir without the user's or system's config or hooks getting a say.
func gitCmd(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := executil.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(withoutEnv(os.Environ(), "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY"),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	return cmd
}

func withoutEnv(env []string, names ...string) []string {
	out := env[:0:0]
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		drop := false
		for _, n := range names {
			if k == n {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	return out
}

// TarStats describes a verified tarball.
type TarStats struct {
	Files int
	Bytes int64
}

// VerifyTar reads the whole tarball at file and accepts it only when every entry is a
// regular file, a directory or a symlink with a relative, clean name inside the tree
// (no absolute paths, no "..", no links pointing outside it).
func VerifyTar(file string) (TarStats, error) {
	var st TarStats
	f, err := os.Open(file)
	if err != nil {
		return st, err
	}
	defer f.Close()
	tr := tar.NewReader(bufio.NewReader(f))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return st, nil
		}
		if err != nil {
			return st, fmt.Errorf("%w: %w", ErrBadTar, err)
		}
		if err := SafeTarEntry(h); err != nil {
			return st, err
		}
		if h.Typeflag == tar.TypeReg {
			n, err := io.Copy(io.Discard, tr)
			if err != nil {
				return st, fmt.Errorf("%w: %w", ErrBadTar, err)
			}
			st.Files++
			st.Bytes += n
		}
	}
}

// SafeTarEntry reports whether h may be extracted under a destination directory.
func SafeTarEntry(h *tar.Header) error {
	name := h.Name
	if !localName(strings.TrimSuffix(name, "/")) {
		return fmt.Errorf("%w: entry %q", ErrBadTar, name)
	}
	switch h.Typeflag {
	case tar.TypeReg, tar.TypeDir:
	case tar.TypeSymlink:
		target := h.Linkname
		if target == "" || path.IsAbs(target) || strings.Contains(target, `\`) {
			return fmt.Errorf("%w: link %q -> %q", ErrBadTar, name, target)
		}
		if !localName(path.Join(path.Dir(strings.TrimSuffix(name, "/")), target)) {
			return fmt.Errorf("%w: link %q -> %q leaves the tree", ErrBadTar, name, target)
		}
	default:
		return fmt.Errorf("%w: entry %q has type %q", ErrBadTar, name, string(h.Typeflag))
	}
	return nil
}

// localName: a non-empty, slash-separated, clean relative path that stays inside.
func localName(n string) bool {
	if n == "" || n == "." || path.IsAbs(n) || strings.ContainsAny(n, "\\\x00") || len(n) > 4096 {
		return false
	}
	if c := path.Clean(n); c != n || c == ".." || strings.HasPrefix(c, "../") {
		return false
	}
	if len(n) >= 2 && n[1] == ':' { // a Windows drive
		return false
	}
	return true
}
