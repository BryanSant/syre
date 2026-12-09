package gitutil

import (
	"context"
	"testing"
)

// ShowFile returns a file's bytes exactly as committed, trailing newlines included.
func TestShowFileKeepsTrailingNewlines(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := initCheckpointTestRepo(t)
	writeSnapFile(t, dir, "spec.yml", "a: 1\n\n")
	mustRunGit(t, dir, "add", "spec.yml")
	mustRunGit(t, dir, "commit", "-q", "-m", "spec")
	data, found, err := ShowFile(ctx, dir, "HEAD", "spec.yml")
	if err != nil || !found || string(data) != "a: 1\n\n" {
		t.Fatalf("ShowFile = %q %v %v", data, found, err)
	}
	if _, found, err := ShowFile(ctx, dir, "HEAD", "missing.yml"); err != nil || found {
		t.Fatalf("missing file: %v %v", found, err)
	}
}
