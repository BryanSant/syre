package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/BryanSant/syre/internal/store"
)

func TestMigration024DiscoveryIgnoredRepos(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Ignore by remote URL (normalizes key).
	if err := st.IgnoreRepo(ctx, store.IgnoredRepo{
		RemoteURL: "https://GitHub.com/Acme/Legacy.git",
		Path:      "/src/legacy",
	}); err != nil {
		t.Fatalf("IgnoreRepo(remote): %v", err)
	}
	// Ignore by local path only.
	if err := st.IgnoreRepo(ctx, store.IgnoredRepo{
		Path: "/src/local-only",
	}); err != nil {
		t.Fatalf("IgnoreRepo(path): %v", err)
	}
	// Idempotent re-ignore updates without error.
	if err := st.IgnoreRepo(ctx, store.IgnoredRepo{
		Key:       "github.com/Acme/Legacy",
		RemoteURL: "git@github.com:Acme/Legacy.git",
	}); err != nil {
		t.Fatalf("IgnoreRepo(upsert): %v", err)
	}

	list, err := st.ListIgnoredRepos(ctx)
	if err != nil {
		t.Fatalf("ListIgnoredRepos: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("len(ignored) = %d, want 2: %+v", len(list), list)
	}
	byKey := map[string]store.IgnoredRepo{}
	for _, ir := range list {
		byKey[ir.Key] = ir
	}
	if ir, ok := byKey["github.com/Acme/Legacy"]; !ok || ir.Path != "/src/legacy" {
		t.Errorf("legacy ignored entry = %+v (ok=%v)", ir, ok)
	}
	if _, ok := byKey["/src/local-only"]; !ok {
		t.Errorf("local-only ignored entry missing: %+v", list)
	}

	// Unignore using raw URL form.
	if err := st.UnignoreRepo(ctx, "https://github.com/Acme/Legacy.git"); err != nil {
		t.Fatalf("UnignoreRepo: %v", err)
	}
	list, err = st.ListIgnoredRepos(ctx)
	if err != nil {
		t.Fatalf("ListIgnoredRepos after unignore: %v", err)
	}
	if len(list) != 1 || list[0].Key != "/src/local-only" {
		t.Fatalf("after unignore = %+v, want only /src/local-only", list)
	}
}
