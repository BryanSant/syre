package registry

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/oci"
)

// Deps is what a Service is built from.
type Deps struct {
	Store    Store
	Projects Projects
	// Blobs is the hub's blob store: layers, configs and manifests live there.
	Blobs blob.Store
	// Keeper protects blobs the registry is about to name from the blob collector.
	Keeper Keeper
	// MaxBlob is the largest blob the store takes (0: no limit).
	MaxBlob int64
	// UploadDir holds the bytes of uploads in progress (absolute; created).
	UploadDir string
	Logger    *slog.Logger
	// Now is the clock (nil: time.Now).
	Now func() time.Time
}

// Service is the registry's contract: the Distribution API handler (registryhttp), its
// REST handler for the web app (registryapi), Settings → Storage and the blob collector
// call these methods only.
type Service struct {
	store    Store
	projects Projects
	blobs    blob.Store
	keeper   Keeper
	maxBlob  int64
	dir      string
	logger   *slog.Logger
	now      func() time.Time

	mu      sync.Mutex
	uploads map[string]*uploadLock // per upload being used: its requests one at a time
}

// New builds the Service.
func New(d Deps) (*Service, error) {
	if d.Blobs == nil {
		return nil, errors.New("the registry needs the hub's blob store")
	}
	if !filepath.IsAbs(d.UploadDir) {
		return nil, fmt.Errorf("the registry's upload directory %q is not absolute", d.UploadDir)
	}
	if err := os.MkdirAll(d.UploadDir, 0o700); err != nil {
		return nil, fmt.Errorf("create the registry's upload directory: %w", err)
	}
	s := &Service{store: d.Store, projects: d.Projects, blobs: d.Blobs, keeper: d.Keeper, maxBlob: d.MaxBlob, dir: d.UploadDir,
		logger: cmp.Or(d.Logger, slog.Default()), now: d.Now, uploads: map[string]*uploadLock{}}
	if s.now == nil {
		s.now = time.Now
	}
	if s.keeper == nil {
		s.keeper = noKeeper{}
	}
	return s, nil
}

type noKeeper struct{}

func (noKeeper) Keep(blob.Digest) {}

// MaxBlob is the largest blob accepted (0: no limit).
func (s *Service) MaxBlob() int64 { return s.maxBlob }

// --- names ----------------------------------------------------------------------

// keys maps each project to its key in repository names.
func (s *Service) keys(ctx context.Context) (map[string]Project, map[string]string, error) {
	all, err := s.projects.Projects(ctx)
	if err != nil {
		return nil, nil, err
	}
	bySegment := map[string]Project{}
	keyOf := map[string]string{}
	for _, p := range all {
		k := ProjectKey(p, all)
		bySegment[k] = p
		bySegment[p.SID] = p
		keyOf[p.ID] = k
	}
	return bySegment, keyOf, nil
}

// project finds the project a repository name's first component names.
func (s *Service) project(ctx context.Context, segment string) (Project, error) {
	bySegment, _, err := s.keys(ctx)
	if err != nil {
		return Project{}, err
	}
	p, ok := bySegment[segment]
	if !ok {
		return Project{}, notFound(CodeNameUnknown, "no project %q: a repository is named <project>/<name>, the project by its key or sid", segment)
	}
	return p, nil
}

// repo resolves a repository name; create makes the repository of a push.
func (s *Service) repo(ctx context.Context, name string, create bool) (Repository, error) {
	seg, path, err := splitName(name)
	if err != nil {
		return Repository{}, err
	}
	p, err := s.project(ctx, seg)
	if err != nil {
		return Repository{}, err
	}
	if create {
		return s.store.EnsureRepo(ctx, p.ID, path, s.now().UTC())
	}
	r, err := s.store.GetRepo(ctx, p.ID, path)
	if errors.Is(err, ErrNotFound) {
		return Repository{}, notFound(CodeNameUnknown, "no repository %s", name)
	}
	return r, err
}

// Exists checks a repository exists (NAME_UNKNOWN).
func (s *Service) Exists(ctx context.Context, name string) error {
	_, err := s.repo(ctx, name, false)
	return err
}

func parseDigest(s string) (blob.Digest, error) {
	d, err := blob.ParseDigest(s)
	if err != nil {
		return "", errorf(CodeDigestInvalid, "%q is not a sha256 digest (the only algorithm this registry takes)", s)
	}
	return d, nil
}

// --- blobs ----------------------------------------------------------------------

// OpenBlob opens a blob the repository holds (HEAD and GET; BLOB_UNKNOWN when it does
// not). A client asking is often about to name the blob in a manifest: the collector
// keeps it, and an old link is renewed. The caller closes it.
func (s *Service) OpenBlob(ctx context.Context, name, digest string) (io.ReadSeekCloser, blob.Info, error) {
	r, d, err := s.blobOf(ctx, name, digest)
	if err != nil {
		return nil, blob.Info{}, err
	}
	s.keeper.Keep(d)
	rc, info, err := s.blobs.Get(ctx, d)
	if errors.Is(err, blob.ErrNotFound) {
		return nil, blob.Info{}, notFound(CodeBlobUnknown, "blob %s is gone from the store", d)
	}
	if err == nil {
		s.touchLink(ctx, r.ID, d, info.Size)
	}
	return rc, info, err
}

func (s *Service) blobOf(ctx context.Context, name, digest string) (Repository, blob.Digest, error) {
	d, err := parseDigest(digest)
	if err != nil {
		return Repository{}, "", err
	}
	r, err := s.repo(ctx, name, false)
	if err != nil {
		return Repository{}, "", err
	}
	if _, err := s.store.GetLink(ctx, r.ID, d); errors.Is(err, ErrNotFound) {
		return Repository{}, "", notFound(CodeBlobUnknown, "%s holds no blob %s", name, d)
	} else if err != nil {
		return Repository{}, "", err
	}
	return r, d, nil
}

// touchLink renews an old link a client just asked about (it is about to name it in a
// manifest), so the retention step does not forget it in between.
func (s *Service) touchLink(ctx context.Context, repoID string, d blob.Digest, size int64) {
	l, err := s.store.GetLink(ctx, repoID, d)
	if err != nil || s.now().Sub(l.LinkedAt) < time.Hour {
		return
	}
	if err := s.store.LinkBlob(ctx, repoID, d, size, s.now().UTC()); err != nil {
		s.logger.Warn("registry: renew a blob link failed", "repo_id", repoID, "digest", d, "err", err)
	}
}

// PutBlob stores a whole blob in one request (POST …/blobs/uploads/?digest=).
func (s *Service) PutBlob(ctx context.Context, name, digest string, size int64, body io.Reader) error {
	d, err := parseDigest(digest)
	if err != nil {
		return err
	}
	r, err := s.repo(ctx, name, true)
	if err != nil {
		return err
	}
	return s.store1(ctx, r, d, size, body)
}

// store1 puts bytes in the blob store as d and links them to the repository.
func (s *Service) store1(ctx context.Context, r Repository, d blob.Digest, size int64, body io.Reader) error {
	s.keeper.Keep(d)
	info, err := s.blobs.Put(ctx, d, size, body)
	switch {
	case errors.Is(err, blob.ErrDigestMismatch):
		return errorf(CodeDigestInvalid, "%v", err)
	case errors.Is(err, blob.ErrTooLarge):
		return fmt.Errorf("%w: %w", ErrTooLarge, errorf(CodeSizeInvalid, "%v", err))
	case err != nil:
		return err
	}
	return s.store.LinkBlob(ctx, r.ID, d, info.Size, s.now().UTC())
}

// UploadState is where an upload is.
type UploadState struct {
	ID string
	// Name is the repository's name.
	Name string
	// Offset is how many bytes it holds.
	Offset int64
}

func (s *Service) uploadPath(id string) string { return filepath.Join(s.dir, id) }

// uploadLock is one upload's lock and how many requests hold or wait for it.
type uploadLock struct {
	mu   sync.Mutex
	refs int
}

// lockUpload serializes one upload's requests. The lock is kept only while a request
// holds or waits for it, so ids that name no upload leave nothing behind.
func (s *Service) lockUpload(id string) func() {
	s.mu.Lock()
	l, ok := s.uploads[id]
	if !ok {
		l = &uploadLock{}
		s.uploads[id] = l
	}
	l.refs++
	s.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		s.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(s.uploads, id)
		}
		s.mu.Unlock()
	}
}

// StartUpload starts an upload into the repository (creating it).
func (s *Service) StartUpload(ctx context.Context, name string) (UploadState, error) {
	r, err := s.repo(ctx, name, true)
	if err != nil {
		return UploadState{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return UploadState{}, err
	}
	now := s.now().UTC()
	if err := os.WriteFile(s.uploadPath(id.String()), nil, 0o600); err != nil {
		return UploadState{}, err
	}
	if err := s.store.CreateUpload(ctx, Upload{ID: id.String(), RepoID: r.ID, StartedAt: now, UpdatedAt: now}); err != nil {
		_ = os.Remove(s.uploadPath(id.String())) // the row's error is the one to report
		return UploadState{}, err
	}
	return UploadState{ID: id.String(), Name: name}, nil
}

// upload finds an upload of the repository (BLOB_UPLOAD_UNKNOWN), expiring one that sat
// too long.
func (s *Service) upload(ctx context.Context, name, id string) (Upload, error) {
	r, err := s.repo(ctx, name, false)
	if err != nil {
		return Upload{}, err
	}
	if _, err := uuid.Parse(id); err != nil {
		return Upload{}, notFound(CodeBlobUploadUnknown, "no upload %q", id)
	}
	u, err := s.store.GetUpload(ctx, id)
	if errors.Is(err, ErrNotFound) || (err == nil && u.RepoID != r.ID) {
		return Upload{}, notFound(CodeBlobUploadUnknown, "no upload %s in %s", id, name)
	}
	if err != nil {
		return Upload{}, err
	}
	if s.now().Sub(u.UpdatedAt) > UploadExpiry {
		s.dropUpload(ctx, u.ID)
		return Upload{}, notFound(CodeBlobUploadUnknown, "upload %s expired", id)
	}
	return u, nil
}

func (s *Service) offset(id string) (int64, error) {
	fi, err := os.Stat(s.uploadPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, notFound(CodeBlobUploadUnknown, "upload %s has lost its bytes", id)
	}
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// UploadStatus is where an upload is (GET of its URL).
func (s *Service) UploadStatus(ctx context.Context, name, id string) (UploadState, error) {
	defer s.lockUpload(id)()
	if _, err := s.upload(ctx, name, id); err != nil {
		return UploadState{}, err
	}
	n, err := s.offset(id)
	return UploadState{ID: id, Name: name, Offset: n}, err
}

// AppendUpload adds body to an upload. start is where the chunk begins (from its
// Content-Range; -1 when it has none): it must be where the upload is (ErrOutOfOrder).
// A chunk that fails part way is not kept.
func (s *Service) AppendUpload(ctx context.Context, name, id string, start int64, body io.Reader) (UploadState, error) {
	defer s.lockUpload(id)()
	if _, err := s.upload(ctx, name, id); err != nil {
		return UploadState{}, err
	}
	n, err := s.append(id, start, body)
	if err != nil {
		return UploadState{}, err
	}
	if err := s.store.TouchUpload(ctx, id, s.now().UTC()); err != nil {
		return UploadState{}, err
	}
	return UploadState{ID: id, Name: name, Offset: n}, nil
}

// append writes body at the end of the upload's file; on any failure the file is cut
// back to where it was.
func (s *Service) append(id string, start int64, body io.Reader) (int64, error) {
	f, err := os.OpenFile(s.uploadPath(id), os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, notFound(CodeBlobUploadUnknown, "upload %s has lost its bytes", id)
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	if start >= 0 && start != size {
		return size, fmt.Errorf("%w: %w", ErrOutOfOrder, errorf(CodeBlobUploadInvalid, "the chunk starts at %d; the upload holds %d bytes", start, size))
	}
	src := body
	if s.maxBlob > 0 {
		src = io.LimitReader(body, s.maxBlob-size+1)
	}
	n, err := io.Copy(f, src)
	if err == nil && s.maxBlob > 0 && size+n > s.maxBlob {
		err = fmt.Errorf("%w: %w", ErrTooLarge, errorf(CodeSizeInvalid, "more than %d bytes", s.maxBlob))
	}
	if err != nil {
		if terr := f.Truncate(size); terr != nil {
			return size, errors.Join(err, terr)
		}
		return size, err
	}
	return size + n, f.Sync()
}

// FinishUpload adds body (may be empty) to an upload and stores it as digest: checked,
// moved into the blob store, held by the repository. A mismatch drops the upload.
func (s *Service) FinishUpload(ctx context.Context, name, id, digest string, body io.Reader) error {
	d, err := parseDigest(digest)
	if err != nil {
		return err
	}
	defer s.lockUpload(id)()
	u, err := s.upload(ctx, name, id)
	if err != nil {
		return err
	}
	if _, err := s.append(id, -1, body); err != nil {
		return err
	}
	r, err := s.store.GetRepoByID(ctx, u.RepoID)
	if err != nil {
		return err
	}
	f, err := os.Open(s.uploadPath(id))
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close() // the stat's error is the one to report
		return err
	}
	err = s.store1(ctx, r, d, fi.Size(), f)
	_ = f.Close() // read to its end
	var e *Error
	if err == nil || (errors.As(err, &e) && e.Code == CodeDigestInvalid) {
		s.dropUpload(ctx, id)
	}
	return err
}

// CancelUpload drops an upload (DELETE of its URL).
func (s *Service) CancelUpload(ctx context.Context, name, id string) error {
	defer s.lockUpload(id)()
	if _, err := s.upload(ctx, name, id); err != nil {
		return err
	}
	s.dropUpload(ctx, id)
	return nil
}

// dropUpload forgets an upload and its bytes.
func (s *Service) dropUpload(ctx context.Context, id string) {
	if err := s.store.DeleteUpload(ctx, id); err != nil && !errors.Is(err, ErrNotFound) {
		s.logger.Warn("registry: forget an upload failed", "upload", id, "err", err)
	}
	if err := os.Remove(s.uploadPath(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.logger.Warn("registry: remove an upload's bytes failed", "upload", id, "err", err)
	}
}

// Mount makes the repository hold a blob the repository from holds (cross-repository
// mount). false when from does not hold it: the caller starts an upload instead.
func (s *Service) Mount(ctx context.Context, name, digest, from string) (bool, error) {
	d, err := parseDigest(digest)
	if err != nil {
		return false, err
	}
	src, err := s.repo(ctx, from, false)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		var e *Error
		if errors.As(err, &e) && e.Code == CodeNameInvalid {
			return false, nil
		}
		return false, err
	}
	if _, err := s.store.GetLink(ctx, src.ID, d); errors.Is(err, ErrNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	s.keeper.Keep(d)
	info, err := s.blobs.Stat(ctx, d)
	if errors.Is(err, blob.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	r, err := s.repo(ctx, name, true)
	if err != nil {
		return false, err
	}
	return true, s.store.LinkBlob(ctx, r.ID, d, info.Size, s.now().UTC())
}

// DeleteBlob makes the repository stop holding a blob (its bytes go when nothing
// names them).
func (s *Service) DeleteBlob(ctx context.Context, name, digest string) error {
	r, d, err := s.blobOf(ctx, name, digest)
	if err != nil {
		return err
	}
	return s.store.UnlinkBlob(ctx, r.ID, d)
}

// --- manifests ------------------------------------------------------------------

// isDigestRef reports whether a manifest reference is a digest (else a tag).
func isDigestRef(ref string) bool { return strings.Contains(ref, ":") }

// PutManifest stores a manifest under ref (a tag, or its own digest). Every blob it
// names must be held by the repository and every manifest it lists be in it
// (MANIFEST_BLOB_UNKNOWN); its subject need not exist.
func (s *Service) PutManifest(ctx context.Context, name, ref, contentType string, body []byte) (Manifest, error) {
	p, err := oci.ParseManifest(contentType, body)
	if err != nil {
		return Manifest{}, errorf(CodeManifestInvalid, "%v", err)
	}
	d := blob.Digest(p.Digest)
	tag := ""
	if isDigestRef(ref) {
		want, err := parseDigest(ref)
		if err != nil {
			return Manifest{}, err
		}
		if want != d {
			return Manifest{}, errorf(CodeDigestInvalid, "the manifest is %s, not %s", d, want)
		}
	} else {
		if err := oci.ValidTag(ref); err != nil {
			return Manifest{}, errorf(CodeManifestInvalid, "%v", err)
		}
		tag = ref
	}
	r, err := s.repo(ctx, name, true)
	if err != nil {
		return Manifest{}, err
	}
	return s.putManifest(ctx, r, name, tag, p, body)
}

// putManifest stores a parsed manifest in repository r (named name) under tag ("": by
// its digest only).
func (s *Service) putManifest(ctx context.Context, r Repository, name, tag string, p oci.Parsed, body []byte) (Manifest, error) {
	d := blob.Digest(p.Digest)
	m := Manifest{RepoID: r.ID, Digest: d, MediaType: p.MediaType, Size: p.Size, ArtifactType: p.ArtifactType, Annotations: p.Annotations}
	if p.Subject != nil {
		m.Subject = blob.Digest(p.Subject.Digest)
	}
	for _, b := range p.Blobs {
		bd := blob.Digest(b.Digest)
		if _, err := s.store.GetLink(ctx, r.ID, bd); errors.Is(err, ErrNotFound) {
			return Manifest{}, errorf(CodeManifestBlobUnknown, "%s holds no blob %s", name, bd)
		} else if err != nil {
			return Manifest{}, err
		}
		s.keeper.Keep(bd)
		if _, err := s.blobs.Stat(ctx, bd); err != nil {
			return Manifest{}, errorf(CodeManifestBlobUnknown, "blob %s is gone from the store: push it again", bd)
		}
		m.Refs = append(m.Refs, Ref{Digest: bd, Size: b.Size, Kind: RefBlob})
	}
	for _, c := range p.Manifests {
		cd := blob.Digest(c.Digest)
		if _, err := s.store.GetManifest(ctx, r.ID, cd); errors.Is(err, ErrNotFound) {
			return Manifest{}, errorf(CodeManifestBlobUnknown, "%s holds no manifest %s (push an index's manifests first)", name, cd)
		} else if err != nil {
			return Manifest{}, err
		}
		s.keeper.Keep(cd)
		m.Refs = append(m.Refs, Ref{Digest: cd, Size: c.Size, Kind: RefManifest})
	}
	m.Refs = slices.CompactFunc(m.Refs, func(a, b Ref) bool { return a.Digest == b.Digest && a.Kind == b.Kind })
	s.keeper.Keep(d)
	if _, err := s.blobs.Put(ctx, d, int64(len(body)), bytes.NewReader(body)); err != nil {
		if errors.Is(err, blob.ErrTooLarge) {
			return Manifest{}, fmt.Errorf("%w: %w", ErrTooLarge, errorf(CodeSizeInvalid, "%v", err))
		}
		return Manifest{}, err
	}
	now := s.now().UTC()
	m.CreatedAt = now
	if err := s.store.PutManifest(ctx, m, tag, now); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// resolveManifest finds the manifest ref (tag or digest) names in a repository.
func (s *Service) resolveManifest(ctx context.Context, name, ref string) (Repository, Manifest, error) {
	r, err := s.repo(ctx, name, false)
	if err != nil {
		return Repository{}, Manifest{}, err
	}
	var d blob.Digest
	if isDigestRef(ref) {
		if d, err = parseDigest(ref); err != nil {
			return Repository{}, Manifest{}, err
		}
	} else {
		if err := oci.ValidTag(ref); err != nil {
			return Repository{}, Manifest{}, notFound(CodeManifestUnknown, "%v", err)
		}
		t, err := s.store.GetTag(ctx, r.ID, ref)
		if errors.Is(err, ErrNotFound) {
			return Repository{}, Manifest{}, notFound(CodeManifestUnknown, "%s has no tag %s", name, ref)
		}
		if err != nil {
			return Repository{}, Manifest{}, err
		}
		d = t.Digest
	}
	m, err := s.store.GetManifest(ctx, r.ID, d)
	if errors.Is(err, ErrNotFound) {
		return Repository{}, Manifest{}, notFound(CodeManifestUnknown, "%s has no manifest %s", name, d)
	}
	return r, m, err
}

// GetManifest opens the manifest ref names. The caller closes it.
func (s *Service) GetManifest(ctx context.Context, name, ref string) (Manifest, io.ReadSeekCloser, error) {
	_, m, err := s.resolveManifest(ctx, name, ref)
	if err != nil {
		return Manifest{}, nil, err
	}
	s.keeper.Keep(m.Digest)
	rc, _, err := s.blobs.Get(ctx, m.Digest)
	if errors.Is(err, blob.ErrNotFound) {
		return Manifest{}, nil, notFound(CodeManifestUnknown, "manifest %s is gone from the store", m.Digest)
	}
	return m, rc, err
}

// DeleteManifest deletes a tag (the manifest stays), or by digest a manifest and every
// tag of it.
func (s *Service) DeleteManifest(ctx context.Context, name, ref string) error {
	r, err := s.repo(ctx, name, false)
	if err != nil {
		return err
	}
	if !isDigestRef(ref) {
		if err := s.store.DeleteTag(ctx, r.ID, ref); errors.Is(err, ErrNotFound) {
			return notFound(CodeManifestUnknown, "%s has no tag %s", name, ref)
		} else if err != nil {
			return err
		}
		return nil
	}
	d, err := parseDigest(ref)
	if err != nil {
		return err
	}
	if err := s.store.DeleteManifest(ctx, r.ID, d); errors.Is(err, ErrNotFound) {
		return notFound(CodeManifestUnknown, "%s has no manifest %s", name, d)
	} else if err != nil {
		return err
	}
	return nil
}

// Tags lists a repository's tags after last, at most n (n < 0: all); more says another
// page follows.
func (s *Service) Tags(ctx context.Context, name, last string, n int) ([]string, bool, error) {
	r, err := s.repo(ctx, name, false)
	if err != nil {
		return nil, false, err
	}
	limit := -1
	if n >= 0 {
		limit = n + 1
	}
	tags, err := s.store.ListTags(ctx, r.ID, last, limit)
	if err != nil {
		return nil, false, err
	}
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		out = append(out, t.Name)
	}
	if n >= 0 && len(out) > n {
		return out[:n], true, nil
	}
	return out, false, nil
}

// Catalog lists every repository's name after last, at most n (n < 0: all).
func (s *Service) Catalog(ctx context.Context, last string, n int) ([]string, bool, error) {
	_, keyOf, err := s.keys(ctx)
	if err != nil {
		return nil, false, err
	}
	repos, err := s.store.ListRepos(ctx, "")
	if err != nil {
		return nil, false, err
	}
	var names []string
	for _, r := range repos {
		if k, ok := keyOf[r.ProjectID]; ok {
			names = append(names, Name(k, r.Path))
		}
	}
	slices.Sort(names)
	i, _ := slices.BinarySearch(names, last)
	if last != "" && i < len(names) && names[i] == last {
		i++
	}
	names = names[i:]
	if n >= 0 && len(names) > n {
		return names[:n], true, nil
	}
	return names, false, nil
}

// Referrers lists the repository's manifests whose subject is digest, as descriptors
// (only those of artifactType when it is set).
func (s *Service) Referrers(ctx context.Context, name, digest, artifactType string) ([]oci.Descriptor, error) {
	d, err := parseDigest(digest)
	if err != nil {
		return nil, err
	}
	r, err := s.repo(ctx, name, false)
	if err != nil {
		return nil, err
	}
	ms, err := s.store.Referrers(ctx, r.ID, d)
	if err != nil {
		return nil, err
	}
	out := []oci.Descriptor{}
	for _, m := range ms {
		if artifactType != "" && m.ArtifactType != artifactType {
			continue
		}
		out = append(out, oci.Descriptor{MediaType: m.MediaType, Digest: oci.Digest(m.Digest), Size: m.Size, ArtifactType: m.ArtifactType,
			Annotations: m.Annotations})
	}
	return out, nil
}

// --- events ---------------------------------------------------------------------

// OnProjectDeleted forgets a deleted project's repositories (their blobs go when nothing
// names them). Idempotent.
func (s *Service) OnProjectDeleted(ctx context.Context, _ events.Meta, ev events.ProjectDeleted) error {
	n, err := s.store.DeleteProject(ctx, ev.ProjectID)
	if err != nil {
		return err
	}
	if n > 0 {
		s.logger.Info("registry: forgot a deleted project's repositories", "project_id", ev.ProjectID, "repositories", n)
	}
	return nil
}
