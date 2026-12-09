package registry

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/blob"
)

// RepositoryView is a repository as the web app lists it.
type RepositoryView struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	// Name is its full name, "<project key>/<path>": what `docker pull <hub>/<name>`
	// takes.
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	Tags      []TagView `json:"tags"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TagView is a tag with the manifest it names.
type TagView struct {
	Name      string      `json:"name"`
	Digest    blob.Digest `json:"digest"`
	MediaType string      `json:"media_type"`
	// Size is the manifest's and everything it names (an index: its images too).
	Size      int64     `json:"size"`
	UpdatedAt time.Time `json:"updated_at"`
}

// maxTagsShown bounds the tags a view lists per repository (newest names last).
const maxTagsShown = 200

// ProjectView is a project's part of the registry: the key its repositories are named
// by, and its repositories with their tags.
type ProjectView struct {
	ProjectID    string           `json:"project_id"`
	Key          string           `json:"key"`
	Repositories []RepositoryView `json:"repositories"`
}

// Project lists the repositories of the project ref names (its id, sid, name or key).
func (s *Service) Project(ctx context.Context, ref string) (ProjectView, error) {
	all, err := s.projects.Projects(ctx)
	if err != nil {
		return ProjectView{}, err
	}
	keys := ProjectKeys(all)
	for _, p := range all {
		key := keys[p.ID]
		if ref == p.ID || ref == p.SID || ref == key || strings.EqualFold(ref, p.Name) {
			repos, err := s.repositories(ctx, p.ID, key)
			return ProjectView{ProjectID: p.ID, Key: key, Repositories: repos}, err
		}
	}
	return ProjectView{}, fmt.Errorf("%w: project %s", ErrNotFound, ref)
}

// repositories lists a project's repositories with their tags.
func (s *Service) repositories(ctx context.Context, projectID, key string) ([]RepositoryView, error) {
	repos, err := s.store.ListRepos(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]RepositoryView, 0, len(repos))
	for _, r := range repos {
		v := RepositoryView{ID: r.ID, ProjectID: r.ProjectID, Name: Name(key, r.Path), Path: r.Path, Tags: []TagView{}, UpdatedAt: r.UpdatedAt}
		tags, err := s.store.ListTags(ctx, r.ID, "", maxTagsShown)
		if err != nil {
			return nil, err
		}
		for _, t := range tags {
			tv := TagView{Name: t.Name, Digest: t.Digest, UpdatedAt: t.UpdatedAt}
			if m, err := s.store.GetManifest(ctx, r.ID, t.Digest); err == nil {
				tv.MediaType = m.MediaType
				tv.Size = s.totalSize(ctx, r.ID, m.Digest, m.Size, 0)
			}
			v.Tags = append(v.Tags, tv)
		}
		out = append(out, v)
	}
	return out, nil
}

// totalSize is a manifest's size and what it names (an index's images, two levels at
// most).
func (s *Service) totalSize(ctx context.Context, repoID string, d blob.Digest, own int64, depth int) int64 {
	total := own
	refs, err := s.store.ManifestRefs(ctx, repoID, d)
	if err != nil {
		return total
	}
	for _, r := range refs {
		switch r.Kind {
		case RefBlob:
			total += r.Size
		case RefManifest:
			if depth < 2 {
				total += s.totalSize(ctx, repoID, r.Digest, r.Size, depth+1)
			} else {
				total += r.Size
			}
		}
	}
	return total
}

// DeleteTag deletes a tag of a repository (by id); the manifest stays until retention
// finds nothing else names it.
func (s *Service) DeleteTag(ctx context.Context, repoID, tag string) error {
	if _, err := s.store.GetRepoByID(ctx, repoID); err != nil {
		return err
	}
	if err := s.store.DeleteTag(ctx, repoID, tag); err != nil {
		if errors.Is(err, ErrNotFound) {
			return fmt.Errorf("%w: tag %s", ErrNotFound, tag)
		}
		return err
	}
	return nil
}
