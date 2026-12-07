package probe

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestArchives(t *testing.T) {
	dir := t.TempDir()
	if m, err := Archives(dir); !errors.Is(err, ErrNoArchive) || m.Archives != 0 || m.Dir != dir {
		t.Fatalf("empty dir: %+v %v", m, err)
	}
	for _, name := range []string{
		"syre-backup-20261201T030000Z.tar.gz",
		"syre-backup-20261205T030000Z.tar.gz",
		"syre-backup-20261206T030000Z.tar.gz.part", // being written
		"syre-backup-nottime.tar.gz",
		"notes.txt",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "syre-backup-20261207T030000Z.tar.gz"), 0o700); err != nil {
		t.Fatal(err)
	}
	m, err := Archives(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 5, 3, 0, 0, 0, time.UTC)
	if m.Archives != 2 || m.Newest != "syre-backup-20261205T030000Z.tar.gz" || !m.At.Equal(want) {
		t.Fatalf("archives = %+v", m)
	}
	if _, err := Archives(filepath.Join(dir, "missing")); err == nil || errors.Is(err, ErrNoArchive) {
		t.Fatalf("a missing directory: %v", err)
	}
}

func TestDisk(t *testing.T) {
	m, err := Disk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if m.TotalBytes == 0 || m.FreeBytes > m.TotalBytes {
		t.Fatalf("disk = %+v", m)
	}
	if p := m.UsedPercent(); p < 0 || p > 100 {
		t.Fatalf("used %v%%", p)
	}
	if _, err := Disk(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("measured a missing path")
	}
}

func TestTLSAddress(t *testing.T) {
	for _, c := range []struct{ in, host, dial string }{
		{"example.com", "example.com", "example.com:443"},
		{"example.com:8443", "example.com", "example.com:8443"},
		{"https://example.com/healthz", "example.com", "example.com:443"},
		{"https://example.com:9443", "example.com", "example.com:9443"},
		{"10.0.0.5:443", "10.0.0.5", "10.0.0.5:443"},
		{"[::1]:8443", "::1", "[::1]:8443"},
	} {
		host, dial, err := TLSAddress(c.in)
		if err != nil || host != c.host || dial != c.dial {
			t.Errorf("TLSAddress(%q) = %q %q %v, want %q %q", c.in, host, dial, err, c.host, c.dial)
		}
	}
	for _, bad := range []string{"", "http://example.com", "https://", "example.com/path", "two words"} {
		if _, _, err := TLSAddress(bad); err == nil {
			t.Errorf("TLSAddress(%q) took it", bad)
		}
	}
}

// certFor makes a self-signed certificate for 127.0.0.1 valid from notBefore to notAfter.
func certFor(t *testing.T, notBefore, notAfter time.Time) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "svc.test"},
		Issuer: pkix.Name{CommonName: "svc.test"}, DNSNames: []string{"svc.test"}, IPAddresses: nil,
		NotBefore: notBefore, NotAfter: notAfter, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// tlsServer serves cert; it returns its host:port.
func tlsServer(t *testing.T, cert tls.Certificate) string {
	t.Helper()
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return strings.TrimPrefix(ts.URL, "https://")
}

func TestTLSReadsTheExpiry(t *testing.T) {
	now := time.Now().UTC()
	in12 := now.Add(12 * 24 * time.Hour).Truncate(time.Second)
	addr := tlsServer(t, certFor(t, now.Add(-time.Hour), in12))
	// Untrusted (self-signed) and named by IP: still measured.
	for _, a := range []string{addr, "https://" + addr + "/healthz"} {
		m, err := TLS(context.Background(), a, "svc.test")
		if err != nil {
			t.Fatal(err)
		}
		if !m.NotAfter.Equal(in12) || m.Subject != "svc.test" || m.Issuer != "svc.test" || m.Address != a {
			t.Fatalf("measure of %s = %+v, want not_after %s", a, m, in12)
		}
	}
	// An expired certificate is measured too (the judge fails it).
	gone := now.Add(-48 * time.Hour).Truncate(time.Second)
	m, err := TLS(context.Background(), tlsServer(t, certFor(t, now.Add(-30*24*time.Hour), gone)), "")
	if err != nil || !m.NotAfter.Equal(gone) {
		t.Fatalf("expired: %+v %v", m, err)
	}
	// Nothing listening: an error, not a measure.
	ts := httptest.NewServer(http.NotFoundHandler())
	plain := strings.TrimPrefix(ts.URL, "http://")
	ts.Close()
	if _, err := TLS(context.Background(), plain, ""); err == nil {
		t.Fatal("measured a closed port")
	}
}

// fakeCommands answers LookPath for the paths it has and Output with canned output.
type fakeCommands struct {
	have map[string]bool
	out  map[string][2]string // command line -> stdout, stderr
	fail map[string]bool
	ran  []string
}

func (f *fakeCommands) LookPath(file string) (string, error) {
	if f.have[file] {
		return "/usr/bin/" + filepath.Base(file), nil
	}
	return "", exec.ErrNotFound
}

func (f *fakeCommands) Output(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
	line := strings.Join(append([]string{filepath.Base(name)}, args...), " ")
	f.ran = append(f.ran, line)
	o := f.out[line]
	if f.fail[line] {
		return []byte(o[0]), []byte(o[1]), errors.New("exit status 1")
	}
	return []byte(o[0]), []byte(o[1]), nil
}

const aptSimulate = `NOTE: This is only a simulation!
      apt-get needs root privileges for real execution.
Reading package lists...
Calculating upgrade...
The following packages will be upgraded:
  libc6 openssl tzdata
3 upgraded, 0 newly installed, 0 to remove and 0 not upgraded.
Inst libc6 [2.36-9+deb12u4] (2.36-9+deb12u7 Debian-Security:12/stable-security [amd64])
Inst openssl [3.0.13-0ubuntu3.1] (3.0.13-0ubuntu3.4 Ubuntu:24.04/noble-updates, Ubuntu:24.04/noble-security [amd64])
Inst tzdata [2024a-0ubuntu0.24.04] (2024b-0ubuntu0.24.04 Ubuntu:24.04/noble-updates [all])
Conf libc6 (2.36-9+deb12u7 Debian-Security:12/stable-security [amd64])
`

const dnf4 = `FEDORA-2024-1a2b3c4d5e Moderate/Sec.  curl-8.6.0-8.fc40.x86_64
FEDORA-2024-1a2b3c4d5e Moderate/Sec.  libcurl-8.6.0-8.fc40.x86_64
FEDORA-2024-9f8e7d6c5b Important/Sec. curl-8.6.0-8.fc40.x86_64
`

const dnf5 = `Name                   Type     Severity  Package                           Issued
FEDORA-2024-1a2b3c4d5e security Moderate  curl-8.6.0-8.fc40.x86_64          2024-05-01 00:00:00
FEDORA-2024-77aa88bb99 security Important openssl-libs-3.2.1-2.fc40.x86_64  2024-05-02 00:00:00
`

func TestUpdates(t *testing.T) {
	ctx := context.Background()
	// Ubuntu: apt-check, which prints on stderr.
	f := &fakeCommands{have: map[string]bool{AptCheck: true, "apt-get": true},
		out: map[string][2]string{"apt-check": {"", "12;3"}}}
	if m, err := updates(ctx, f); err != nil || m.Security != 3 || m.Total != 12 || m.Source != "apt-check" {
		t.Fatalf("apt-check: %+v %v", m, err)
	}
	// apt-check broken: apt-get's simulation says the same.
	f = &fakeCommands{have: map[string]bool{AptCheck: true, "apt-get": true}, fail: map[string]bool{"apt-check": true},
		out: map[string][2]string{"apt-get -s -q upgrade": {aptSimulate, ""}}}
	if m, err := updates(ctx, f); err != nil || m.Security != 2 || m.Total != 3 || m.Source != "apt-get" {
		t.Fatalf("apt-get: %+v %v (ran %v)", m, err, f.ran)
	}
	// Fedora: dnf from its cache, dnf 4 and dnf 5 output.
	for out, want := range map[string]int{dnf4: 2, dnf5: 2, "": 0} {
		f = &fakeCommands{have: map[string]bool{"dnf": true}, out: map[string][2]string{"dnf -q -C updateinfo list --security": {out, ""}}}
		if m, err := updates(ctx, f); err != nil || m.Security != want || m.Source != "dnf" {
			t.Fatalf("dnf %q: %+v %v", out, m, err)
		}
	}
	// dnf without a cache.
	f = &fakeCommands{have: map[string]bool{"dnf": true}, fail: map[string]bool{"dnf -q -C updateinfo list --security": true},
		out: map[string][2]string{"dnf -q -C updateinfo list --security": {"", "Cache-only enabled but no cache for 'fedora'"}}}
	if _, err := updates(ctx, f); err == nil || !strings.Contains(err.Error(), "no cache") {
		t.Fatalf("dnf without a cache: %v", err)
	}
	// Neither.
	if _, err := updates(ctx, &fakeCommands{}); !errors.Is(err, ErrNoPackageManager) {
		t.Fatalf("no package manager: %v", err)
	}
	// The parsers.
	if _, _, err := ParseAptCheck([]byte("garbage")); err == nil {
		t.Fatal("apt-check garbage parsed")
	}
	if total, sec, err := ParseAptCheck([]byte("W: some warning\n4;1")); err != nil || total != 4 || sec != 1 {
		t.Fatalf("apt-check after a warning: %d %d %v", total, sec, err)
	}
}

// TestUpdatesOnThisMachine reads this machine's package manager for real (read-only, no
// root): SYRE_TEST_UPDATES=1 on a Debian, Ubuntu or Fedora machine.
func TestUpdatesOnThisMachine(t *testing.T) {
	if os.Getenv("SYRE_TEST_UPDATES") == "" {
		t.Skip("SYRE_TEST_UPDATES=1 reads this machine's pending security updates")
	}
	m, err := Updates(context.Background(), System{})
	if err != nil {
		t.Fatal(err)
	}
	if m.Source == "" || m.Security < 0 || m.Total < m.Security && m.Source != "dnf" {
		t.Fatalf("updates = %+v", m)
	}
	t.Logf("pending: %+v", m)
}
