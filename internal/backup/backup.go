// Package backup writes and restores a snapshot of a hub (`syre backup`, `syre restore`;
// docs/design/githost.md, "Backup"). Once the hub hosts repos it is the only copy of
// their code, so a backup holds everything a hub needs to start again elsewhere:
//
//	manifest.json                     what is in it: versions, every file's size and SHA-256, the repos and their refs
//	hub/syre.db                       the database, a consistent snapshot (VACUUM INTO) taken while the hub runs
//	hub/hub.toml                      the hub's configuration (when it has one)
//	hub/<key files>                   the secret key, the recovery key's tokens file, the transfer grant key,
//	                                  the hub's SSH key and the git SSH host key
//	git/<project sid>/<repo sid>.git.bundle   `git bundle --all` of each hosted repo (an empty repo has none)
//	blobs/<sha256 hex>                the blob store's blobs, with --blobs (the manifest lists them always)
//
// The archive is a gzip'd tar written with mode 0600: it holds the hub's secret key and
// credentials, so it must be kept like them. A restore goes into an empty Syre home only.
package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/githost/githostsql"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

// Format is the archive's format version; a restore refuses any other.
const Format = 1

// Role is what a file of the hub's is.
type Role string

const (
	RoleDatabase   Role = "database"
	RoleConfig     Role = "config"
	RoleTokens     Role = "tokens"
	RoleSecretKey  Role = "secret_key"
	RoleGrantKey   Role = "grant_key"
	RoleHubSSHKey  Role = "hub_ssh_key"
	RoleHubSSHPub  Role = "hub_ssh_key_pub"
	RoleGitHostKey Role = "git_host_key"
	RoleGitHostPub Role = "git_host_key_pub"
	RoleBundle     Role = "bundle"
	RoleBlob       Role = "blob"
)

const (
	manifestName       = "manifest.json"
	archivePrefixHub   = "hub/"
	archivePrefixGit   = "git/"
	archivePrefixBlobs = "blobs/"
	bundleSuffix       = ".bundle"
	stagingPrefix      = ".syre-backup-"
	archiveTimeLayout  = "20060102T150405Z"
	maxManifestBytes   = 64 << 20
	restoreDirPerm     = 0o700
	restoreFilePerm    = 0o600
	archiveFilePerm    = 0o600
	// defaultBranch is HEAD of a restored repo that had no HEAD branch.
	defaultBranch = "main"
)

// Layout is where a hub keeps what a backup holds (from its configuration). An empty
// path is a file the hub does not have.
type Layout struct {
	// DBPath is the database; Config the hub.toml.
	DBPath string
	Config string
	// Files are the hub's other files by role (tokens, keys).
	Files map[Role]string
	// GitDir holds the hosted repos; BlobsDir the blob store.
	GitDir   string
	BlobsDir string
}

// File is one file in the archive.
type File struct {
	Path   string `json:"path"`
	Role   Role   `json:"role"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Repo is one hosted repo in the archive.
type Repo struct {
	RepoID string `json:"repo_id"`
	// Dir is its place under the git directory ("<project sid>/<repo sid>.git").
	Dir  string       `json:"dir"`
	Head string       `json:"head,omitempty"`
	Refs githost.Refs `json:"refs"`
	// Bundle is its bundle in the archive ("" for an empty repo).
	Bundle string `json:"bundle,omitempty"`
}

// BlobEntry is one blob of the store.
type BlobEntry struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// Blobs is the blob store's manifest.
type Blobs struct {
	// Included: the archive holds the blobs (--blobs), not only their list.
	Included bool        `json:"included"`
	Count    int         `json:"count"`
	Bytes    int64       `json:"bytes"`
	List     []BlobEntry `json:"list"`
}

// Manifest describes an archive.
type Manifest struct {
	Format         int       `json:"format"`
	SyreVersion    string    `json:"syre_version"`
	SchemaChecksum string    `json:"schema_checksum"`
	CreatedAt      time.Time `json:"created_at"`
	// ContainsSecrets: the archive holds the hub's secret key and credentials.
	ContainsSecrets bool `json:"contains_secrets"`
	// Notes say what a restore must know (the secret key came from the environment).
	Notes []string `json:"notes,omitempty"`
	Files []File   `json:"files"`
	Repos []Repo   `json:"repos"`
	Blobs Blobs    `json:"blobs"`
}

// Options of Create.
type Options struct {
	// OutDir is where the archive is written.
	OutDir string
	// Blobs includes the blob store's blobs, not only their list.
	Blobs bool
	// Version is the syre version making it.
	Version string
	// Notes are added to the manifest.
	Notes []string
	Now   time.Time
}

// keyRoles are the hub's files other than the database and its configuration, in
// archive order.
var keyRoles = []Role{RoleTokens, RoleSecretKey, RoleGrantKey, RoleHubSSHKey, RoleHubSSHPub, RoleGitHostKey, RoleGitHostPub}

// Create writes a backup of the hub laid out as l into opts.OutDir and returns its path:
// syre-backup-<UTC time>.tar.gz, mode 0600.
func Create(ctx context.Context, l Layout, opts Options) (string, Manifest, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if err := os.MkdirAll(opts.OutDir, restoreDirPerm); err != nil {
		return "", Manifest{}, err
	}
	stage, err := os.MkdirTemp(opts.OutDir, stagingPrefix)
	if err != nil {
		return "", Manifest{}, err
	}
	defer func() { _ = os.RemoveAll(stage) }() // the staging copy is in the archive by then (or useless)

	m := Manifest{Format: Format, SyreVersion: opts.Version, SchemaChecksum: sqlite.SchemaChecksum(), CreatedAt: now,
		ContainsSecrets: true, Notes: opts.Notes, Repos: []Repo{}, Files: []File{}}

	// The database first: the repos it lists are the ones bundled.
	snap := filepath.Join(stage, "syre.db")
	if err := sqlite.Snapshot(ctx, l.DBPath, snap); err != nil {
		return "", Manifest{}, err
	}
	repos, err := hostedRepos(ctx, snap)
	if err != nil {
		return "", Manifest{}, err
	}
	for _, r := range repos {
		entry, err := bundleRepo(ctx, l.GitDir, stage, r)
		if err != nil {
			return "", Manifest{}, err
		}
		m.Repos = append(m.Repos, entry)
	}

	name := "syre-backup-" + now.Format(archiveTimeLayout) + ".tar.gz"
	final := filepath.Join(opts.OutDir, name)
	if _, err := os.Stat(final); err == nil {
		return "", Manifest{}, fmt.Errorf("%s exists already", final)
	}
	part := final + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, archiveFilePerm)
	if err != nil {
		return "", Manifest{}, err
	}
	written := false
	defer func() {
		if !written {
			_ = f.Close()       // the archive failed: nothing to keep
			_ = os.Remove(part) // a partial archive is no backup
		}
	}()
	zw := gzip.NewWriter(f)
	tw := tar.NewWriter(zw)
	a := &archive{tw: tw, now: now}

	if err := a.addHub(ctx, &m, l, stage, opts.Blobs); err != nil {
		return "", Manifest{}, err
	}
	raw, err := json.Marshal(m, json.Deterministic(true))
	if err != nil {
		return "", Manifest{}, err
	}
	if err := a.addBytes(manifestName, raw); err != nil {
		return "", Manifest{}, err
	}
	if err := tw.Close(); err != nil {
		return "", Manifest{}, err
	}
	if err := zw.Close(); err != nil {
		return "", Manifest{}, err
	}
	if err := f.Sync(); err != nil {
		return "", Manifest{}, err
	}
	if err := f.Close(); err != nil {
		return "", Manifest{}, err
	}
	if err := atomicfile.Replace(part, final); err != nil {
		return "", Manifest{}, err
	}
	written = true
	return final, m, nil
}

// bundleRepo bundles the hosted repo r of gitDir into stage and answers its
// manifest entry, with the refs its bundle carries.
func bundleRepo(ctx context.Context, gitDir, stage string, r githost.Repo) (Repo, error) {
	dir := filepath.Join(gitDir, filepath.FromSlash(r.Dir))
	if _, err := os.Stat(dir); err != nil {
		return Repo{}, fmt.Errorf("hosted repo %s: %w", r.Dir, err)
	}
	refs, err := githost.ReadRefs(ctx, dir)
	if err != nil {
		return Repo{}, err
	}
	head, _ := githost.Head(ctx, dir) //nolint:errcheck // a repo with no HEAD branch is restored on main
	entry := Repo{RepoID: r.RepoID, Dir: r.Dir, Head: head, Refs: refs}
	file := filepath.Join(stage, "git", filepath.FromSlash(r.Dir)+bundleSuffix)
	if err := os.MkdirAll(filepath.Dir(file), restoreDirPerm); err != nil {
		return Repo{}, err
	}
	ok, err := githost.WriteBundle(ctx, dir, file, nil)
	if err != nil {
		return Repo{}, fmt.Errorf("bundle %s: %w", r.Dir, err)
	}
	if ok {
		entry.Bundle = archivePrefixGit + r.Dir + bundleSuffix
		// The bundle was written after the refs were read: it may hold newer ones (a
		// push in between). Its own refs are what a restore gets.
		if entry.Refs, err = bundleRefs(ctx, file); err != nil {
			return Repo{}, err
		}
	}
	return entry, nil
}

// addHub adds the hub's files to the archive, recording them in m: the
// database snapshot, the configuration, the key files, the repos' bundles
// staged in stage, and the blob store (its blobs when withBlobs).
func (a *archive) addHub(ctx context.Context, m *Manifest, l Layout, stage string, withBlobs bool) error {
	if err := a.addFile(ctx, m, archivePrefixHub+"syre.db", RoleDatabase, filepath.Join(stage, "syre.db")); err != nil {
		return err
	}
	if l.Config != "" {
		if err := a.addIfExists(ctx, m, archivePrefixHub+"hub.toml", RoleConfig, l.Config); err != nil {
			return err
		}
	}
	for _, role := range keyRoles {
		if p := l.Files[role]; p != "" {
			if err := a.addIfExists(ctx, m, archivePrefixHub+filepath.Base(p), role, p); err != nil {
				return err
			}
		}
	}
	for _, r := range m.Repos {
		if r.Bundle == "" {
			continue
		}
		if err := a.addFile(ctx, m, r.Bundle, RoleBundle, filepath.Join(stage, filepath.FromSlash(r.Bundle))); err != nil {
			return err
		}
	}
	return a.addBlobs(ctx, m, l.BlobsDir, withBlobs)
}

// hostedRepos lists the hosted repos the database snapshot records.
func hostedRepos(ctx context.Context, snap string) ([]githost.Repo, error) {
	db, err := sqlite.OpenReadOnly(ctx, snap)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return githostsql.New(db, nil).List(ctx)
}

// bundleRefs reads the refs a bundle carries.
func bundleRefs(ctx context.Context, file string) (githost.Refs, error) {
	heads, err := githost.BundleHeads(ctx, file)
	if err != nil {
		return nil, err
	}
	refs := githost.Refs{}
	for name, obj := range heads {
		if strings.HasPrefix(name, "refs/") {
			refs[name] = obj
		}
	}
	return refs, nil
}

// archive writes a tar.
type archive struct {
	tw  *tar.Writer
	now time.Time
}

func (a *archive) header(name string, size int64) *tar.Header {
	return &tar.Header{Name: name, Mode: archiveFilePerm, Size: size, ModTime: a.now, Typeflag: tar.TypeReg, Format: tar.FormatPAX}
}

func (a *archive) addBytes(name string, b []byte) error {
	if err := a.tw.WriteHeader(a.header(name, int64(len(b)))); err != nil {
		return err
	}
	_, err := a.tw.Write(b)
	return err
}

func (a *archive) addIfExists(ctx context.Context, m *Manifest, name string, role Role, src string) error {
	if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return a.addFile(ctx, m, name, role, src)
}

// addFile copies src into the archive as name, recording its size and SHA-256.
func (a *archive) addFile(ctx context.Context, m *Manifest, name string, role Role, src string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	sum, err := a.copy(ctx, name, info.Size(), f)
	if err != nil {
		return fmt.Errorf("%s: %w", src, err)
	}
	m.Files = append(m.Files, File{Path: name, Role: role, Size: info.Size(), SHA256: sum})
	return nil
}

// copy writes size bytes of r into the archive as name and returns their SHA-256.
func (a *archive) copy(ctx context.Context, name string, size int64, r io.Reader) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := a.tw.WriteHeader(a.header(name, size)); err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(a.tw, h), io.LimitReader(r, size))
	if err != nil {
		return "", err
	}
	if n != size {
		return "", fmt.Errorf("read %d of %d bytes (the file changed)", n, size)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// addBlobs lists the blob store in the manifest and, when include, copies its blobs.
func (a *archive) addBlobs(ctx context.Context, m *Manifest, dir string, include bool) error {
	m.Blobs = Blobs{Included: include, List: []BlobEntry{}}
	if dir == "" {
		return nil
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	disk, err := blob.NewDisk(dir, 0)
	if err != nil {
		return err
	}
	var infos []blob.Info
	if err := disk.Walk(ctx, func(i blob.Info) error {
		infos = append(infos, i)
		return nil
	}); err != nil {
		return err
	}
	for _, i := range infos {
		m.Blobs.List = append(m.Blobs.List, BlobEntry{Digest: string(i.Digest), Size: i.Size})
		m.Blobs.Count++
		m.Blobs.Bytes += i.Size
		if !include {
			continue
		}
		r, info, err := disk.Get(ctx, i.Digest)
		if err != nil {
			return err
		}
		name := archivePrefixBlobs + i.Digest.Hex()
		sum, err := a.copy(ctx, name, info.Size, r)
		_ = r.Close() // read-only
		if err != nil {
			return fmt.Errorf("blob %s: %w", i.Digest, err)
		}
		m.Files = append(m.Files, File{Path: name, Role: RoleBlob, Size: info.Size, SHA256: sum})
	}
	return nil
}

// Extract unpacks the archive into dir (made, mode 0700), checks every file against the
// manifest and returns it. An archive of another format, or one whose files do not match,
// is refused.
func Extract(ctx context.Context, archivePath, dir string) (Manifest, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return Manifest{}, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return Manifest{}, fmt.Errorf("%s is not a Syre backup: %w", archivePath, err)
	}
	defer zr.Close()
	if err := os.MkdirAll(dir, restoreDirPerm); err != nil {
		return Manifest{}, err
	}
	tr := tar.NewReader(zr)
	sums := map[string]File{}
	var raw []byte
	for {
		if err := ctx.Err(); err != nil {
			return Manifest{}, err
		}
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Manifest{}, fmt.Errorf("read %s: %w", archivePath, err)
		}
		if h.Typeflag != tar.TypeReg {
			return Manifest{}, fmt.Errorf("unexpected entry %q in the backup", h.Name)
		}
		if h.Name == manifestName {
			if raw, err = io.ReadAll(io.LimitReader(tr, maxManifestBytes)); err != nil {
				return Manifest{}, err
			}
			continue
		}
		if !safeName(h.Name) {
			return Manifest{}, fmt.Errorf("unexpected path %q in the backup", h.Name)
		}
		dst := filepath.Join(dir, filepath.FromSlash(h.Name))
		if err := os.MkdirAll(filepath.Dir(dst), restoreDirPerm); err != nil {
			return Manifest{}, err
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, restoreFilePerm)
		if err != nil {
			return Manifest{}, err
		}
		hsum := sha256.New()
		n, err := io.Copy(io.MultiWriter(out, hsum), tr)
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return Manifest{}, err
		}
		sums[h.Name] = File{Path: h.Name, Size: n, SHA256: hex.EncodeToString(hsum.Sum(nil))}
	}
	if raw == nil {
		return Manifest{}, fmt.Errorf("%s is not a Syre backup (no manifest)", archivePath)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, fmt.Errorf("the backup's manifest: %w", err)
	}
	if m.Format != Format {
		return Manifest{}, fmt.Errorf("the backup is format %d; this syre restores format %d", m.Format, Format)
	}
	for _, want := range m.Files {
		got, ok := sums[want.Path]
		if !ok {
			return Manifest{}, fmt.Errorf("the backup lacks %s", want.Path)
		}
		if got.Size != want.Size || got.SHA256 != want.SHA256 {
			return Manifest{}, fmt.Errorf("%s in the backup does not match its checksum", want.Path)
		}
		delete(sums, want.Path)
	}
	for name := range sums {
		return Manifest{}, fmt.Errorf("the backup holds %s, which its manifest does not list", name)
	}
	return m, nil
}

// safeName reports whether an archive path stays inside the extraction directory.
func safeName(name string) bool {
	if name == "" || strings.Contains(name, "\\") || path.IsAbs(name) || path.Clean(name) != name || strings.HasPrefix(name, "../") || name == ".." {
		return false
	}
	return strings.HasPrefix(name, archivePrefixHub) || strings.HasPrefix(name, archivePrefixGit) || strings.HasPrefix(name, archivePrefixBlobs)
}

// file is the extracted file of role in m ("" for none).
func (m Manifest) file(role Role) (File, bool) {
	for _, f := range m.Files {
		if f.Role == role {
			return f, true
		}
	}
	return File{}, false
}

// ExtractedConfig is the hub.toml an extracted backup holds ("" for none).
func (m Manifest) ExtractedConfig(dir string) string {
	if f, ok := m.file(RoleConfig); ok {
		return filepath.Join(dir, filepath.FromSlash(f.Path))
	}
	return ""
}

// ErrNotEmpty: a restore's target is not empty.
var ErrNotEmpty = errors.New("restore needs an empty Syre home")

// Place restores what Extract unpacked into dir to the hub laid out as l: the database,
// configuration and keys, each hosted repo from its bundle (configured as the hub makes
// them) and the blobs. Nothing is overwritten: a file or repo that exists is refused
// before anything is written.
func Place(ctx context.Context, m Manifest, dir string, l Layout) error {
	if m.SchemaChecksum != sqlite.SchemaChecksum() {
		return fmt.Errorf("the backup's database was made by another Syre build (%s); restore it with that build", m.SyreVersion)
	}
	type move struct{ src, dst string }
	var moves []move
	targets := map[Role]string{RoleDatabase: l.DBPath, RoleConfig: l.Config}
	for _, r := range keyRoles {
		targets[r] = l.Files[r]
	}
	for _, f := range m.Files {
		switch f.Role {
		case RoleDatabase, RoleConfig, RoleTokens, RoleSecretKey, RoleGrantKey, RoleHubSSHKey, RoleHubSSHPub, RoleGitHostKey, RoleGitHostPub:
			dst := targets[f.Role]
			if dst == "" {
				return fmt.Errorf("this hub has no place for the backup's %s", f.Role)
			}
			moves = append(moves, move{src: filepath.Join(dir, filepath.FromSlash(f.Path)), dst: dst})
		case RoleBundle, RoleBlob:
		}
	}
	for _, mv := range moves {
		if err := absent(mv.dst); err != nil {
			return err
		}
	}
	for _, r := range m.Repos {
		if err := absent(filepath.Join(l.GitDir, filepath.FromSlash(r.Dir))); err != nil {
			return err
		}
	}
	for _, mv := range moves {
		if err := os.MkdirAll(filepath.Dir(mv.dst), restoreDirPerm); err != nil {
			return err
		}
		if err := copyFile(mv.src, mv.dst); err != nil {
			return err
		}
	}
	for _, r := range m.Repos {
		if err := restoreRepo(ctx, r, dir, l.GitDir); err != nil {
			return fmt.Errorf("hosted repo %s: %w", r.Dir, err)
		}
	}
	if m.Blobs.Included && len(m.Blobs.List) > 0 {
		disk, err := blob.NewDisk(l.BlobsDir, 0)
		if err != nil {
			return err
		}
		for _, b := range m.Blobs.List {
			dg, err := blob.ParseDigest(b.Digest)
			if err != nil {
				return err
			}
			src, err := os.Open(filepath.Join(dir, "blobs", dg.Hex()))
			if err != nil {
				return err
			}
			_, err = disk.Put(ctx, dg, b.Size, src)
			_ = src.Close() // read-only
			if err != nil {
				return fmt.Errorf("blob %s: %w", dg, err)
			}
		}
	}
	return nil
}

// restoreRepo makes the bare repository of r from its bundle.
func restoreRepo(ctx context.Context, r Repo, dir, gitDir string) error {
	if !validRepoDir(r.Dir) {
		return fmt.Errorf("invalid directory %q", r.Dir)
	}
	dst := filepath.Join(gitDir, filepath.FromSlash(r.Dir))
	if err := os.MkdirAll(filepath.Dir(dst), restoreDirPerm); err != nil {
		return err
	}
	head := r.Head
	if head == "" {
		head = defaultBranch
	}
	if err := githost.InitBare(ctx, dst, head); err != nil {
		return err
	}
	if r.Bundle == "" {
		return nil
	}
	if err := githost.FetchBundle(ctx, dst, filepath.Join(dir, filepath.FromSlash(r.Bundle)), r.Head); err != nil {
		return err
	}
	got, err := githost.ReadRefs(ctx, dst)
	if err != nil {
		return err
	}
	if len(githost.Diff(r.Refs, got)) > 0 {
		return errors.New("its refs after the restore differ from the backup's")
	}
	return nil
}

func validRepoDir(d string) bool {
	parts := strings.Split(d, "/")
	if len(parts) != 2 || !strings.HasSuffix(parts[1], ".git") {
		return false
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." || strings.ContainsAny(p, `\:`) {
			return false
		}
	}
	return true
}

func absent(p string) error {
	if _, err := os.Lstat(p); err == nil {
		return fmt.Errorf("%w: %s exists", ErrNotEmpty, p)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, restoreFilePerm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close() // the copy failed already
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close() // the sync failed already
		return err
	}
	return out.Close()
}

// EmptyHome reports whether dir is a Syre home a restore may fill: missing or empty.
func EmptyHome(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("%w: %s holds %d entries (%s, ...)", ErrNotEmpty, dir, len(entries), entries[0].Name())
	}
	return nil
}
