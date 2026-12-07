package registry

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/BryanSant/syre/internal/blob"
)

// The registry's part in blob garbage collection (docs/design/registry.md, "Garbage
// collection"). Mark and sweep has two halves:
//
//   - Compact, the registry's retention step, decides what is live and forgets the
//     rest: a manifest is live when a tag names it, when a live index lists it, when its
//     subject is live (a referrer of a live manifest), or when it is younger than Grace
//     (a push in progress). A blob a repository holds is kept while a manifest of it
//     names it or it was linked within Grace (an upload before its manifest). Uploads
//     with no request for UploadExpiry are dropped, and empty repositories after Grace.
//   - ReferencedDigests (blob.Referrer) marks every digest the registry still records;
//     the blob domain's collector sweeps what no domain marks.

// ReferencedDigests is every digest the registry names: its manifests, what they name,
// the blobs its repositories hold.
func (s *Service) ReferencedDigests(ctx context.Context) ([]blob.Digest, error) {
	return s.store.Digests(ctx)
}

// CompactResult is what one Compact batch did.
type CompactResult struct {
	// Rows are the manifests, blob links, uploads and repositories forgotten.
	Rows int64
	Done bool
}

// Compact forgets what is not live as of now (see above), stopping after about limit
// rows (Done false: call again).
func (s *Service) Compact(ctx context.Context, limit int) (CompactResult, error) {
	now := s.now()
	cutoff := now.Add(-Grace).UTC()
	var res CompactResult
	expired, err := s.store.ExpiredUploads(ctx, now.Add(-UploadExpiry).UTC())
	if err != nil {
		return res, err
	}
	for _, u := range expired {
		func() {
			defer s.lockUpload(u.ID)()
			s.dropUpload(ctx, u.ID)
		}()
		res.Rows++
	}
	repos, err := s.store.ListRepos(ctx, "")
	if err != nil {
		return res, err
	}
	for _, r := range repos {
		if limit > 0 && res.Rows >= int64(limit) {
			return res, nil
		}
		nodes, err := s.store.Nodes(ctx, r.ID)
		if err != nil {
			return res, err
		}
		dead := deadManifests(nodes, cutoff)
		if len(dead) > 0 {
			n, err := s.store.DeleteManifests(ctx, r.ID, dead)
			if err != nil {
				return res, err
			}
			res.Rows += n
		}
		n, err := s.store.PruneLinks(ctx, r.ID, cutoff)
		if err != nil {
			return res, err
		}
		res.Rows += n
	}
	n, err := s.store.DeleteEmptyRepos(ctx, cutoff)
	if err != nil {
		return res, err
	}
	res.Rows += n
	s.sweepUploadFiles(ctx)
	res.Done = true
	return res, nil
}

// deadManifests are the manifests of a repository that are not live (see above) and
// were made before cutoff.
func deadManifests(nodes []Node, cutoff time.Time) []blob.Digest {
	byDigest := make(map[blob.Digest]Node, len(nodes))
	for _, n := range nodes {
		byDigest[n.Digest] = n
	}
	live := map[blob.Digest]bool{}
	var mark func(d blob.Digest)
	mark = func(d blob.Digest) {
		n, ok := byDigest[d]
		if !ok || live[d] {
			return
		}
		live[d] = true
		for _, c := range n.Children {
			mark(c)
		}
	}
	for _, n := range nodes {
		if n.Tagged || !n.CreatedAt.Before(cutoff) {
			mark(n.Digest)
		}
	}
	// Referrers of live manifests are live, and what they list; repeat until nothing
	// new is marked (a referrer of a referrer).
	for changed := true; changed; {
		changed = false
		for _, n := range nodes {
			if !live[n.Digest] && n.Subject != "" && live[n.Subject] {
				mark(n.Digest)
				changed = true
			}
		}
	}
	var dead []blob.Digest
	for _, n := range nodes {
		if !live[n.Digest] {
			dead = append(dead, n.Digest)
		}
	}
	return dead
}

// sweepUploadFiles removes files of the upload directory no upload names (a crash
// between the two), once they are older than UploadExpiry.
func (s *Service) sweepUploadFiles(ctx context.Context) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	cutoff := s.now().Add(-UploadExpiry)
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil || !fi.ModTime().Before(cutoff) {
			continue
		}
		if _, err := s.store.GetUpload(ctx, e.Name()); errors.Is(err, ErrNotFound) {
			if err := os.Remove(filepath.Join(s.dir, e.Name())); err != nil {
				s.logger.Warn("registry: remove a stray upload file failed", "file", e.Name(), "err", err)
			}
		}
	}
}

// Stats are the registry's size (Settings → Storage).
func (s *Service) Stats(ctx context.Context) (Counts, error) { return s.store.Counts(ctx) }
