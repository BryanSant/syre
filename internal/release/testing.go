package release

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// TestSite builds a release tree on disk signed with a throwaway key, for tests of the
// updater here and in other packages. Use it with SetKeyForTest(site.SPKI) and a Client
// whose Bases is []string{site.URL()}.
type TestSite struct {
	Dir  string
	SPKI string
	key  *rsa.PrivateKey
}

// NewTestSite makes an empty site in dir with a new RSA-3072 key.
func NewTestSite(dir string) (*TestSite, error) {
	k, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		return nil, err
	}
	return &TestSite{Dir: dir, SPKI: base64.StdEncoding.EncodeToString(der), key: k}, nil
}

// URL is the site's file:// base.
func (s *TestSite) URL() string {
	p := filepath.ToSlash(s.Dir)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // C:/... on Windows
	}
	return "file://" + p
}

// Sign returns the base64 signature over body.
func (s *TestSite) Sign(body []byte) string {
	sum := sha256.Sum256(body)
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(sig)
}

// Publish writes a release: per platform, the combined archive holding the given files
// (name to content; ".exe" is added on Windows) and, when files has a "syred", the
// daemon-only archive holding just that, as a real release ships; its signed
// SHA256SUMS; and (when latest) the signed pointer naming it.
func (s *TestSite) Publish(version string, platforms []Platform, files map[string][]byte, latest bool) error {
	dir := filepath.Join(s.Dir, version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var lines []string
	write := func(name string, p Platform, files map[string][]byte) error {
		var raw []byte
		var err error
		if p.OS == "windows" {
			raw, err = zipOf(files, p)
		} else {
			raw, err = tarGzOf(files, p)
		}
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		lines = append(lines, hex.EncodeToString(sum[:])+"  "+name)
		return nil
	}
	for _, p := range platforms {
		if err := write(ArchiveName(version, p), p, files); err != nil {
			return err
		}
		if syred, ok := files["syred"]; ok {
			if err := write(SyredArchiveName(version, p), p, map[string][]byte{"syred": syred}); err != nil {
				return err
			}
		}
	}
	sort.Strings(lines)
	sums := []byte(strings.Join(lines, "\n") + "\n")
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), sums, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS.sig"), []byte(s.Sign(sums)+"\n"), 0o644); err != nil {
		return err
	}
	if latest {
		return s.Point(version)
	}
	return nil
}

// Point writes the signed pointer naming version.
func (s *TestSite) Point(version string) error {
	body := fmt.Sprintf("version %s\nissued %d\n", version, time.Now().Unix())
	ptr := body + "signature " + s.Sign([]byte(body)) + "\n"
	if err := os.MkdirAll(filepath.Join(s.Dir, "latest"), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(s.Dir, "latest", "LATEST"), []byte(ptr), 0o644)
}

func tarGzOf(files map[string][]byte, p Platform) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range sortedKeys(files) {
		body := files[name]
		if err := tw.WriteHeader(&tar.Header{Name: ExeName(name, p), Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(body); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func zipOf(files map[string][]byte, p Platform) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range sortedKeys(files) {
		w, err := zw.Create(ExeName(name, p))
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(files[name]); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func sortedKeys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
