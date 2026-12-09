package gitutil

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/gitutil/gittest"
	"github.com/BryanSant/syre/internal/protocol"
)

func TestMergeBranchStackedRetargetAfterBlockerSquash(t *testing.T) {
	ctx := context.Background()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}

	gittest.Run(t, repo, "init", "-b", "main")
	gittest.Run(t, repo, "config", "user.email", "test@example.com")
	gittest.Run(t, repo, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "calc.go"), []byte("package calc\n\nfunc Add(a, b int) int { return a - b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "add", "calc.go")
	gittest.Run(t, repo, "commit", "-m", "init buggy Add")

	// Blocker A fixes Add in two commits on syre/ia.
	root := t.TempDir()
	wtA := CheckoutPath(root, "ia", "repo")
	if _, err := CreateCheckout(ctx, CheckoutSpec{Source: repo, Path: wtA, BaseBranch: "main", Branch: "syre/ia"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtA, "calc.go"), []byte("package calc\n\n// Add returns a + b.\nfunc Add(a, b int) int { return a + b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, wtA, "add", "calc.go")
	gittest.Run(t, wtA, "commit", "-m", "fix Add")
	blockerHead := gittest.Run(t, wtA, "rev-parse", "HEAD")

	// Dependent B stacks on syre/ia (only in A's checkout so far) and adds Sub to the
	// same file.
	wtB := CheckoutPath(root, "ib", "repo")
	infoB, err := CreateCheckout(ctx, CheckoutSpec{Source: repo, Path: wtB, BaseBranch: "main", Branch: "syre/ib", StackOn: []string{"syre/ia"}})
	if err != nil {
		t.Fatal(err)
	}
	if infoB.BaseSHA != blockerHead {
		t.Fatalf("infoB.BaseSHA = %q, want %q", infoB.BaseSHA, blockerHead)
	}
	if err := os.WriteFile(filepath.Join(wtB, "calc.go"), []byte("package calc\n\n// Add returns a + b.\nfunc Add(a, b int) int { return a + b }\n\nfunc Sub(a, b int) int { return a - b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, wtB, "add", "calc.go")
	gittest.Run(t, wtB, "commit", "-m", "add Sub")

	// Deliver A into main via squash-merge (local-only).
	resA := MergeBranch(ctx, wtA, protocol.GitMergeRequest{
		SourceBranch:  "syre/ia",
		TargetBranch:  "main",
		Style:         "squash",
		CommitMessage: "Fix Add",
		TaskSID:       "ta",
	})
	if !resA.OK || !resA.Merged {
		t.Fatalf("deliver A failed: %+v", resA)
	}

	// Deliver B into main with StackBaseSHA = infoB.BaseSHA (retargets B onto main).
	resB := MergeBranch(ctx, wtB, protocol.GitMergeRequest{
		SourceBranch:  "syre/ib",
		TargetBranch:  "main",
		Style:         "squash",
		CommitMessage: "Add Sub",
		TaskSID:       "tb",
		StackBaseSHA:  infoB.BaseSHA,
	})
	if !resB.OK || !resB.Merged {
		t.Fatalf("deliver B failed: %+v", resB)
	}

	finalCalc, err := os.ReadFile(filepath.Join(repo, "calc.go"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(finalCalc)
	if !strings.Contains(got, "return a + b") || !strings.Contains(got, "func Sub(a, b int) int") {
		t.Fatalf("main calc.go missing expected changes:\n%s", got)
	}
}
