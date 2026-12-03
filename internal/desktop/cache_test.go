package desktop

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBuildStampChangesWithBinary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "syre")
	if err := os.WriteFile(bin, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	s1 := BuildStamp("dev", bin)
	if s1 == "dev" {
		t.Fatalf("expected file metadata in stamp, got %q", s1)
	}
	// Same file => same stamp.
	if s2 := BuildStamp("dev", bin); s2 != s1 {
		t.Fatalf("stamp changed without file change: %q vs %q", s1, s2)
	}
	// New content / mtime => different stamp even when version is still "dev".
	if err := os.WriteFile(bin, []byte("v2-longer"), 0o755); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(bin, future, future)
	if s3 := BuildStamp("dev", bin); s3 == s1 {
		t.Fatalf("expected stamp to change after binary update, still %q", s3)
	}
}

func TestCacheEpochLifecycle(t *testing.T) {
	t.Parallel()
	stampFile := filepath.Join(t.TempDir(), "app", "cache-epoch")
	if !CacheEpochChanged(stampFile, "1.0.0:10:20") {
		t.Fatal("missing stamp file should report changed")
	}
	if err := WriteCacheEpoch(stampFile, "1.0.0:10:20"); err != nil {
		t.Fatal(err)
	}
	if CacheEpochChanged(stampFile, "1.0.0:10:20") {
		t.Fatal("matching stamp should not report changed")
	}
	if !CacheEpochChanged(stampFile, "1.0.1:10:20") {
		t.Fatal("different stamp should report changed")
	}
}

func TestPurgeWebView2CachePreservesUserState(t *testing.T) {
	t.Parallel()
	udf := t.TempDir()
	// Create cache dirs to be purged.
	cacheFiles := []string{
		filepath.Join(udf, "EBWebView", "Default", "Cache", "Cache_Data", "f_000001"),
		filepath.Join(udf, "EBWebView", "Default", "Code Cache", "js", "index"),
		filepath.Join(udf, "EBWebView", "Default", "Service Worker", "CacheStorage", "data"),
		filepath.Join(udf, "EBWebView", "Default", "CacheStorage", "entry"),
		filepath.Join(udf, "EBWebView", "Default", "GPUCache", "data_0"),
	}
	// Create user state files that must survive.
	keepFiles := []string{
		filepath.Join(udf, "EBWebView", "Default", "Network", "Cookies"),
		filepath.Join(udf, "EBWebView", "Default", "Local Storage", "leveldb", "000001.ldb"),
		filepath.Join(udf, "EBWebView", "Default", "Preferences"),
	}
	for _, f := range append(cacheFiles, keepFiles...) {
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := PurgeWebView2Cache(udf); err != nil {
		t.Fatalf("PurgeWebView2Cache: %v", err)
	}
	for _, f := range cacheFiles {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("expected cache file %s to be deleted", f)
		}
	}
	for _, f := range keepFiles {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("expected user state file %s to survive: %v", f, err)
		}
	}
}
