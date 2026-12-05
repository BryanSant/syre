package sshutil

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BryanSant/syre/internal/release"
)

func startTestReleaseHTTP(t *testing.T, site *release.TestSite) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	fs := http.FileServer(http.Dir(site.Dir))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fs.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestBootstrapMatchingReleaseVersionSkipsTransfer(t *testing.T) {
	t.Setenv(SyredSourceEnv, "remote")
	f := &fakeSSH{knownKey: true, hostBlob: testHostBlob, remote: func(cmd string, stdin []byte) (string, error) {
		if strings.Contains(cmd, "--version") {
			return "syred version 0.7.0\n", nil
		}
		return posixRemote(cmd, stdin)
	}}
	withFakeSSH(t, f)

	res := BootstrapRemoteWorker(context.Background(), BootstrapOptions{
		Target:     "box",
		HubVersion: "0.7.0",
		CacheDir:   t.TempDir(),
	})
	if !res.OK {
		t.Fatalf("bootstrap failed: %+v", res)
	}
	if lastSCP(f) != nil {
		t.Fatalf("expected no scp when remote version matches hub, got %q", lastSCP(f))
	}
}

func TestBootstrapDownloadsCachesAndUpdatesOutdatedRemote(t *testing.T) {
	site, err := release.NewTestSite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wantBin := []byte("syred-0.7.0-linux-amd64-binary")
	if err := site.Publish("0.7.0", []release.Platform{{OS: "linux", Arch: "amd64"}}, map[string][]byte{
		"syre":  []byte("syre"),
		"syred": wantBin,
	}, true); err != nil {
		t.Fatal(err)
	}
	srv, hits := startTestReleaseHTTP(t, site)
	t.Setenv("SYRE_DOWNLOAD_URL", srv.URL)
	t.Setenv(release.ReleaseKeySPKIEnv, site.SPKI)
	t.Setenv(SyredSourceEnv, "remote")

	cacheDir := t.TempDir()

	// Run 1: remote has outdated 0.6.0 -> downloads 0.7.0 archive, extracts on hub, SCPs it.
	var copiedBytes []byte
	f1 := &fakeSSH{knownKey: true, hostBlob: testHostBlob, remote: func(cmd string, stdin []byte) (string, error) {
		if strings.Contains(cmd, "--version") {
			return "syred version 0.6.0\n", nil
		}
		return posixRemote(cmd, stdin)
	}}
	withFakeSSH(t, f1)
	prevRun := run
	run = func(ctx context.Context, name string, args []string, stdin []byte) (string, error) {
		if name == "scp" {
			// Verify the extracted binary exists and has the expected contents while scp runs.
			src := args[len(args)-2]
			b, rerr := os.ReadFile(src)
			if rerr != nil {
				t.Errorf("read extracted binary %s: %v", src, rerr)
			}
			copiedBytes = b
		}
		return prevRun(ctx, name, args, stdin)
	}
	t.Cleanup(func() { run = prevRun })

	res1 := BootstrapRemoteWorker(context.Background(), BootstrapOptions{
		Target:     "bocabox",
		HubVersion: "0.7.0",
		CacheDir:   cacheDir,
	})
	if !res1.OK {
		t.Fatalf("bootstrap 1 failed: %+v", res1)
	}
	if string(copiedBytes) != string(wantBin) {
		t.Fatalf("copied binary = %q, want %q", copiedBytes, wantBin)
	}
	scp1 := lastSCP(f1)
	if scp1 == nil {
		t.Fatal("expected scp on outdated remote")
	}
	// Extracted temp file must be cleaned up after bootstrap returns.
	if _, err := os.Stat(scp1[len(scp1)-2]); !os.IsNotExist(err) {
		t.Fatalf("temp extracted binary %s was not cleaned up", scp1[len(scp1)-2])
	}
	// The compressed syred archive must be cached in CacheDir/<ver>/.
	cachedArc := filepath.Join(cacheDir, "0.7.0", "syred_0.7.0_linux_amd64.tar.gz")
	if _, err := os.Stat(cachedArc); err != nil {
		t.Fatalf("expected compressed archive in cache: %v", err)
	}
	if hits.Load() == 0 {
		t.Fatal("expected HTTP downloads on first bootstrap")
	}

	// Run 2: missing syred on a second Linux machine -> reuses cached compressed archive with ZERO HTTP requests.
	hitsBefore := hits.Load()
	f2 := &fakeSSH{knownKey: true, hostBlob: testHostBlob, remote: func(cmd string, stdin []byte) (string, error) {
		if strings.Contains(cmd, "command -v syred") {
			return "missing:/home/me/.local/bin/syred\nmanaged:/home/me/.local/bin/syred\n", nil
		}
		return posixRemote(cmd, stdin)
	}}
	withFakeSSH(t, f2)
	res2 := BootstrapRemoteWorker(context.Background(), BootstrapOptions{
		Target:     "bocabox2",
		HubVersion: "0.7.0",
		CacheDir:   cacheDir,
	})
	if !res2.OK {
		t.Fatalf("bootstrap 2 failed: %+v", res2)
	}
	if hits.Load() != hitsBefore {
		t.Fatalf("expected cache hit with 0 HTTP requests, got %d new requests", hits.Load()-hitsBefore)
	}
	if lastSCP(f2) == nil {
		t.Fatal("expected scp on second machine")
	}
}

func TestBootstrapDevHubForceRemoteFetchesLatest(t *testing.T) {
	// Even when dist/syred-linux-amd64 exists, SYRE_SYRED_SOURCE=remote forces download.
	writeDist(t, "syred-linux-amd64")

	site, err := release.NewTestSite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := site.Publish("0.8.0", []release.Platform{{OS: "linux", Arch: "amd64"}}, map[string][]byte{
		"syre":  []byte("syre"),
		"syred": []byte("from-remote-0.8.0"),
	}, true); err != nil {
		t.Fatal(err)
	}
	srv, hits := startTestReleaseHTTP(t, site)
	t.Setenv("SYRE_DOWNLOAD_URL", srv.URL)
	t.Setenv(release.ReleaseKeySPKIEnv, site.SPKI)
	t.Setenv(SyredSourceEnv, "remote")

	f := &fakeSSH{knownKey: true, hostBlob: testHostBlob, remote: func(cmd string, stdin []byte) (string, error) {
		if strings.Contains(cmd, "command -v syred") {
			return "missing:/home/me/.local/bin/syred\nmanaged:/home/me/.local/bin/syred\n", nil
		}
		return posixRemote(cmd, stdin)
	}}
	withFakeSSH(t, f)

	res := BootstrapRemoteWorker(context.Background(), BootstrapOptions{
		Target:     "bocabox",
		HubVersion: "dev",
		CacheDir:   t.TempDir(),
	})
	if !res.OK {
		t.Fatalf("bootstrap failed: %+v", res)
	}
	if hits.Load() == 0 {
		t.Fatal("expected remote download when SYRE_SYRED_SOURCE=remote")
	}
}

func TestBootstrapEndUserErrorsHaveNoDevSlop(t *testing.T) {
	t.Setenv(SyredSourceEnv, "remote")

	// Case 1: Unsupported OS/arch (freebsd/amd64)
	f1 := &fakeSSH{knownKey: true, hostBlob: testHostBlob, remote: func(cmd string, stdin []byte) (string, error) {
		if strings.Contains(cmd, "uname -s") {
			return "FreeBSD\nx86_64\n", nil
		}
		if strings.Contains(cmd, "command -v syred") {
			return "missing:/home/me/.local/bin/syred\nmanaged:/home/me/.local/bin/syred\n", nil
		}
		return posixRemote(cmd, stdin)
	}}
	withFakeSSH(t, f1)
	res1 := BootstrapRemoteWorker(context.Background(), BootstrapOptions{
		Target:     "bsdbox",
		HubVersion: "0.7.0",
		CacheDir:   t.TempDir(),
	})
	if res1.OK {
		t.Fatal("expected failure for unsupported platform")
	}
	if !strings.Contains(res1.Error, "no Syre Daemon package is available for bsdbox (freebsd/amd64)") {
		t.Fatalf("unexpected unsupported-platform error: %q", res1.Error)
	}
	for _, banned := range []string{"make build", "bin/", "dist/", "controller"} {
		if strings.Contains(res1.Error, banned) {
			t.Fatalf("error %q must not contain developer jargon %q", res1.Error, banned)
		}
	}

	// Case 2: Supported platform, but download server returns 404 / fails
	emptySrv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(emptySrv.Close)
	t.Setenv("SYRE_DOWNLOAD_URL", emptySrv.URL)

	f2 := &fakeSSH{knownKey: true, hostBlob: testHostBlob, remote: func(cmd string, stdin []byte) (string, error) {
		if strings.Contains(cmd, "command -v syred") {
			return "missing:/home/me/.local/bin/syred\nmanaged:/home/me/.local/bin/syred\n", nil
		}
		return posixRemote(cmd, stdin)
	}}
	withFakeSSH(t, f2)
	res2 := BootstrapRemoteWorker(context.Background(), BootstrapOptions{
		Target:     "bocabox",
		HubVersion: "0.7.0",
		CacheDir:   t.TempDir(),
	})
	if res2.OK {
		t.Fatal("expected failure when download server returns 404")
	}
	if !strings.Contains(res2.Error, "could not download the Syre Daemon for bocabox (linux/amd64) from syre.dev") {
		t.Fatalf("unexpected download-failed error: %q", res2.Error)
	}
	for _, banned := range []string{"make build", "bin/", "dist/", "controller"} {
		if strings.Contains(res2.Error, banned) {
			t.Fatalf("error %q must not contain developer jargon %q", res2.Error, banned)
		}
	}
}

func TestReleaseKeyOverrideIgnoredForRemoteHTTPS(t *testing.T) {
	t.Setenv("SYRE_DOWNLOAD_URL", "https://syre.dev/releases")
	t.Setenv(release.ReleaseKeySPKIEnv, "FAKEKEY")
	c := release.NewClient("test")
	if c.KeySPKI != "" {
		t.Fatalf("KeySPKI must not be set for remote https:// base, got %q", c.KeySPKI)
	}

	t.Setenv("SYRE_DOWNLOAD_URL", "http://127.0.0.1:9999/releases")
	c2 := release.NewClient("test")
	if c2.KeySPKI != "FAKEKEY" {
		t.Fatalf("KeySPKI should be honored for loopback http:// base, got %q", c2.KeySPKI)
	}
}
