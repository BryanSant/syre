package pipeline

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/pipeline/spec"
	"github.com/BryanSant/syre/internal/protocol"
)

// Artifacts of a pipeline run at a commit (docs/design/factory.md, "Blobs and
// artifacts"). When a step's command exits 0, the files it declared in artifacts must be
// in the checkout: each path, or each file a glob matches, is an artifact named by its
// file name. A declared path that matches nothing, a directory, a file outside the
// checkout (through a symlink) or a name another artifact of the run already has fails
// the step. After the whole run passed, each artifact is hashed and uploaded to the
// hub's blob store before the checkout is removed, and the passed result lists them.

// Artifact is one file a step of the run produced.
type Artifact struct {
	Step string
	// Name is the file's base name; Path its slash-separated path in the repo; File its
	// absolute path in the checkout.
	Name, Path, File string
	// Digest and Size are set by Hash.
	Digest blob.Digest
	Size   int64
}

// Protocol is the artifact as a pipeline.result lists it.
func (a Artifact) Protocol() protocol.PipelineArtifact {
	return protocol.PipelineArtifact{Step: a.Step, Name: a.Name, Path: a.Path, Digest: string(a.Digest), Size: a.Size}
}

// Hash computes the file's digest and size.
func (a *Artifact) Hash() error {
	f, err := os.Open(a.File)
	if err != nil {
		return err
	}
	defer f.Close()
	a.Digest, a.Size, err = blob.DigestReader(f)
	return err
}

// artifactSet collects a run's artifacts and keeps their names unique.
type artifactSet struct {
	checkout string
	list     []Artifact
}

// collect finds the files step declared in the checkout and adds them.
func (s *artifactSet) collect(step string, declared []string) error {
	root, err := filepath.EvalSymlinks(s.checkout)
	if err != nil {
		return err
	}
	var problems []string
	for _, d := range declared {
		found, err := s.match(root, d)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		for _, f := range found {
			name := filepath.Base(f)
			if i := slices.IndexFunc(s.list, func(a Artifact) bool { return a.Name == name }); i >= 0 {
				problems = append(problems, fmt.Sprintf("artifact %s is named %q like %s; an artifact's file name is unique in a run", relSlash(root, f), name, s.list[i].Path))
				continue
			}
			s.list = append(s.list, Artifact{Step: step, Name: name, Path: relSlash(root, f), File: f})
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// match resolves one declared path or glob to regular files inside root, in name order.
func (s *artifactSet) match(root, declared string) ([]string, error) {
	pattern := filepath.Join(root, filepath.FromSlash(spec.ArtifactPath(declared)))
	var candidates []string
	if spec.IsArtifactGlob(declared) {
		m, err := filepath.Glob(pattern)
		if err != nil {
			return nil, fmt.Errorf("artifact %s: %w", declared, err)
		}
		candidates = m
	} else if _, err := os.Lstat(pattern); err == nil {
		candidates = []string{pattern}
	}
	var out []string
	for _, c := range candidates {
		real, err := filepath.EvalSymlinks(c)
		if err != nil {
			return nil, fmt.Errorf("artifact %s: %w", relSlash(root, c), err)
		}
		if rel, err := filepath.Rel(root, real); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("artifact %s leaves the checkout", relSlash(root, c))
		}
		fi, err := os.Stat(real)
		if err != nil {
			return nil, err
		}
		if !fi.Mode().IsRegular() {
			if spec.IsArtifactGlob(declared) {
				continue // a glob may match directories too; only files are artifacts
			}
			return nil, fmt.Errorf("artifact %s is not a file", declared)
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("artifact %s is missing: the step did not produce it", declared)
	}
	slices.Sort(out)
	return out, nil
}

func relSlash(root, p string) string {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return filepath.ToSlash(p)
	}
	return filepath.ToSlash(rel)
}
