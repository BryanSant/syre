package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/gitutil/gittest"
	"github.com/BryanSant/syre/internal/protocol"
)

// bareOrigin makes a bare repository at dir whose main branch has one commit with
// file name holding body.
func bareOrigin(t *testing.T, dir, name, body string) {
	t.Helper()
	work := filepath.Join(t.TempDir(), "work")
	initTestRepo(t, work, "main")
	if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, work, "add", name)
	gittest.Run(t, work, "commit", "-m", "seed "+name)
	gittest.Run(t, filepath.Dir(work), "clone", "--bare", "-q", work, dir)
}

// Two projects each have a repo named "api" on one machine: each binding gets its own
// clone (keyed by the repo's id), its checkout starts from its own repo, and delivering
// each checkout lands in its own origin.
func TestProvisionBindingsKeepsSameNamedReposApart(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	originA := filepath.Join(t.TempDir(), "billing", "api.git")
	originB := filepath.Join(t.TempDir(), "search", "api.git")
	bareOrigin(t, originA, "billing.txt", "billing\n")
	bareOrigin(t, originB, "search.txt", "search\n")

	provision := func(sid, repoID, origin string) protocol.TaskCheckout {
		t.Helper()
		prov, err := provisionBindings(ctx, []string{root}, root, sid, sid, []protocol.TaskRepoBinding{{
			RepoID: repoID, RepoName: "api", RemoteURL: origin, BaseBranch: "main", TargetBranch: "syre/" + sid,
		}}, false, repoCloner{}, nil)
		if err != nil {
			t.Fatalf("provision %s: %v", sid, err)
		}
		if len(prov.checkouts) != 1 {
			t.Fatalf("%s: checkouts %+v", sid, prov.checkouts)
		}
		return prov.checkouts[0]
	}
	a := provision("ia1", "repo-billing-api", originA)
	b := provision("ib1", "repo-search-api", originB)

	if a.SourcePath == b.SourcePath {
		t.Fatalf("both checkouts cloned from %s", a.SourcePath)
	}
	for _, c := range []struct {
		co     protocol.TaskCheckout
		repoID string
		has    string
		lacks  string
	}{{a, "repo-billing-api", "billing.txt", "search.txt"}, {b, "repo-search-api", "search.txt", "billing.txt"}} {
		want := gitutil.CloneDir(root, c.repoID)
		if top, ok := gitutil.IsGitRepo(ctx, want); !ok || filepath.Clean(filepath.FromSlash(top)) != filepath.Clean(c.co.SourcePath) {
			t.Fatalf("checkout %s cloned from %s, want %s", c.co.Path, c.co.SourcePath, want)
		}
		if _, err := os.Stat(filepath.Join(c.co.Path, c.has)); err != nil {
			t.Fatalf("checkout %s lacks %s: %v", c.co.Path, c.has, err)
		}
		if _, err := os.Stat(filepath.Join(c.co.Path, c.lacks)); err == nil {
			t.Fatalf("checkout %s has the other repo's %s", c.co.Path, c.lacks)
		}
	}

	// Each run commits its own change; delivering it reaches only its own origin.
	deliver := func(co protocol.TaskCheckout, file, sid string) string {
		t.Helper()
		gittest.Run(t, co.Path, "config", "user.name", "Machine")
		gittest.Run(t, co.Path, "config", "user.email", "machine@example.com")
		if err := os.WriteFile(filepath.Join(co.Path, file), []byte(sid+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, co.Path, "add", file)
		gittest.Run(t, co.Path, "commit", "-m", "work of "+sid)
		res := gitutil.MergeBranch(ctx, co.Path, protocol.GitMergeRequest{
			TargetBranch: "main", Style: "merge", Push: true, CommitMessage: "deliver " + sid, TaskSID: sid,
		})
		if !res.OK || !res.Merged || !res.Pushed {
			t.Fatalf("deliver %s: %+v", sid, res)
		}
		return res.MergeSHA
	}
	shaA := deliver(a, "a-run.txt", "ia1")
	shaB := deliver(b, "b-run.txt", "ib1")
	if shaA == shaB {
		t.Fatalf("both deliveries made merge %s", shaA)
	}
	if got := gittest.Run(t, originA, "rev-parse", "main"); got != shaA {
		t.Fatalf("billing's main %s, want %s", got, shaA)
	}
	if got := gittest.Run(t, originB, "rev-parse", "main"); got != shaB {
		t.Fatalf("search's main %s, want %s", got, shaB)
	}
	if out := gittest.Run(t, originA, "ls-tree", "--name-only", "main"); out != "a-run.txt\nbilling.txt\nfile.txt" {
		t.Fatalf("billing's main has:\n%s", out)
	}
	if out := gittest.Run(t, originB, "ls-tree", "--name-only", "main"); out != "b-run.txt\nfile.txt\nsearch.txt" {
		t.Fatalf("search's main has:\n%s", out)
	}
}
