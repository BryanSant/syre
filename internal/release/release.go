// Package release reads and verifies Syre releases the way the installers do
// (hosting/public/install.sh and install.ps1), so the hub can update itself and every
// syred (SYR-6CE34).
//
// A release lives at <base>/<version>/ (base: https://syre.dev/releases, falling back to
// https://syre.web.app/releases). It holds two archives per OS and CPU (.zip on Windows):
// syre_<version>_<os>_<arch>.tar.gz with syre and syred side by side, which installs and
// updates the hub, and syred_<version>_<os>_<arch>.tar.gz with syred alone, which
// updates a daemon; and SHA256SUMS over them, signed in SHA256SUMS.sig. <base>/latest/LATEST is the signed
// pointer that names the live release:
//
//	version 0.6.0
//	issued 1764547200
//	signature <base64 RSA-3072 PKCS#1 v1.5 SHA-256 over the first two lines>
//
// Both signatures are made with JumpKick's release key, whose public half is built in
// (ReleaseKeySPKI): a mirror or a compromised hub can withhold a release but cannot
// change one.
package release

import (
	"bufio"
	"bytes"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ReleaseKeySPKI is JumpKick's release key (RSA-3072), base64 DER SubjectPublicKeyInfo:
// the same key install.sh and install.ps1 trust.
const ReleaseKeySPKI = "MIIBojANBgkqhkiG9w0BAQEFAAOCAY8AMIIBigKCAYEA2t27ZGJXSS9btuDOBzZN04fq8qcp9Ej/tNbmCpCo10Y6wjcQQY8sJfva4zqvhdZNZz/OEYvwePuZIkTVwmrCOU5jKHeHpP/9m9gYTx7DKr7o5koU/26UOi8kII2LfgU7J5iaYkVR3jUX54lGfXJbNJo2VY7aFRPojW+aCBAI7O0GbQ2h60HK12ltdIk3yomWbBpEYs7XTCScU+jAz2RKpznX966Ue9Obhw5r1/hDITBLbCSEChjsVXwx1343k17xXVgreO8X+gwrwBDw9MwSIpGg5LwJ7enLpW6ua8sfLRnjhyyeBJ+RMrc30KVHfPsgYuSvlF1iCcokM8JJBOK7XGKQSszUn2D/fPC5xjOmDT/4K6c0GnSmybSfzL6zUa5ShIkuiq4eix+WfJ7PGl77vqxQUT4/nURMsFVQJ+Qe9+7pegXbW9/oLZ01/+6AKuZaf7qyMN89p3nGJiOTgACOygY8YEc/Xl3Ue4zxgbu/dR+S3P8dATD2iBhGs6AHR8OPAgMBAAE="

// ReleaseKeySPKIEnv overrides the trusted release public key (base64 DER SPKI) when
// SYRE_DOWNLOAD_URL points to a local test server (http://localhost, http://127.0.0.1,
// or file:///). Ignored for remote https:// URLs.
const ReleaseKeySPKIEnv = "SYRE_RELEASE_KEY_SPKI"

// keySPKI is the key signatures are checked against; tests replace it.
var keySPKI = ReleaseKeySPKI

// SetKeyForTest replaces the release key (base64 SPKI) and returns a function that
// restores it. Only tests (here and in other packages) call it.
func SetKeyForTest(spki string) func() {
	old := keySPKI
	keySPKI = spki
	return func() { keySPKI = old }
}

func publicKeyFrom(spki string) (*rsa.PublicKey, error) {
	der, err := base64.StdEncoding.DecodeString(spki)
	if err != nil {
		return nil, fmt.Errorf("release key: %w", err)
	}
	k, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, fmt.Errorf("release key: %w", err)
	}
	rk, ok := k.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("release key is not RSA")
	}
	return rk, nil
}

// ErrBadSignature: a signature that does not verify against the release key.
var ErrBadSignature = errors.New("the signature does not verify against Syre's release key: the download is corrupt or was tampered with")

var sigRE = regexp.MustCompile(`^[A-Za-z0-9+/]+={0,2}$`)

// VerifySignature checks sig (base64 on one line, as the .sig files and the pointer
// carry it) over body.
func VerifySignature(body []byte, sig string) error {
	return verifySignatureWithKey(body, sig, keySPKI)
}

func verifySignatureWithKey(body []byte, sig, spki string) error {
	sig = strings.TrimRight(sig, "\r\n")
	if !sigRE.MatchString(sig) {
		return errors.New("the signature is malformed")
	}
	raw, err := base64.StdEncoding.DecodeString(sig)
	if err != nil {
		return errors.New("the signature is not valid base64")
	}
	k, err := publicKeyFrom(spki)
	if err != nil {
		return err
	}
	if len(raw) != k.Size() {
		return fmt.Errorf("the signature is %d bytes, not the release key's %d", len(raw), k.Size())
	}
	sum := sha256.Sum256(body)
	if err := rsa.VerifyPKCS1v15(k, crypto.SHA256, sum[:], raw); err != nil {
		return ErrBadSignature
	}
	return nil
}

// Pointer is a verified latest-release pointer.
type Pointer struct {
	Version string
	Issued  time.Time
}

var (
	pointerVersionRE = regexp.MustCompile(`^version ([0-9]+\.[0-9]+\.[0-9]+(?:[-.][A-Za-z0-9]+)*)$`)
	pointerIssuedRE  = regexp.MustCompile(`^issued ([0-9]{1,18})$`)
	pointerSigRE     = regexp.MustCompile(`^signature ([A-Za-z0-9+/]+={0,2})$`)
)

// ParsePointer checks a LATEST file: exactly three LF-terminated lines, nothing after
// them, and a signature over the first two that verifies.
func ParsePointer(raw []byte) (Pointer, error) {
	return parsePointerWithKey(raw, keySPKI)
}

func parsePointerWithKey(raw []byte, spki string) (Pointer, error) {
	malformed := errors.New("the latest-release pointer is malformed")
	if !bytes.HasSuffix(raw, []byte("\n")) {
		return Pointer{}, malformed
	}
	lines := strings.Split(string(raw[:len(raw)-1]), "\n")
	if len(lines) != 3 {
		return Pointer{}, malformed
	}
	v := pointerVersionRE.FindStringSubmatch(lines[0])
	is := pointerIssuedRE.FindStringSubmatch(lines[1])
	sg := pointerSigRE.FindStringSubmatch(lines[2])
	if v == nil || is == nil || sg == nil {
		return Pointer{}, malformed
	}
	body := lines[0] + "\n" + lines[1] + "\n"
	if err := verifySignatureWithKey([]byte(body), sg[1], spki); err != nil {
		return Pointer{}, fmt.Errorf("latest-release pointer: %w", err)
	}
	secs, _ := strconv.ParseInt(is[1], 10, 64)
	return Pointer{Version: v[1], Issued: time.Unix(secs, 0).UTC()}, nil
}

// Sums is a release's verified SHA256SUMS: archive name to lower-case hex SHA-256.
type Sums map[string]string

var sumsEntryRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ParseSums verifies SHA256SUMS against its signature and parses it the way the
// installers do: coreutils format ("<64 hex>  <name>"), each name once.
func ParseSums(sums []byte, sig string) (Sums, error) {
	return parseSumsWithKey(sums, sig, keySPKI)
}

func parseSumsWithKey(sums []byte, sig, spki string) (Sums, error) {
	if err := verifySignatureWithKey(sums, sig, spki); err != nil {
		return nil, fmt.Errorf("SHA256SUMS: %w", err)
	}
	out := Sums{}
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		line := sc.Text()
		if len(line) < 67 || line[64:66] != "  " {
			return nil, errors.New("SHA256SUMS is malformed")
		}
		hash, name := strings.ToLower(line[:64]), line[66:]
		if _, err := hex.DecodeString(hash); err != nil || !sumsEntryRE.MatchString(name) {
			return nil, errors.New("SHA256SUMS is malformed")
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("SHA256SUMS names %s twice", name)
		}
		out[name] = hash
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Platform is an OS and CPU as Go names them (GOOS, GOARCH).
type Platform struct {
	OS   string `json:"os"`
	Arch string `json:"arch"`
}

func (p Platform) String() string { return p.OS + "_" + p.Arch }

// Supported reports whether releases ship an archive for p.
func (p Platform) Supported() bool {
	switch p.OS {
	case "darwin", "linux", "windows":
	default:
		return false
	}
	return p.Arch == "amd64" || p.Arch == "arm64"
}

// ArchiveName is the release archive for p: what tools/release/common.sh archive_name
// writes.
func ArchiveName(version string, p Platform) string {
	if p.OS == "windows" {
		return "syre_" + version + "_" + p.String() + ".zip"
	}
	return "syre_" + version + "_" + p.String() + ".tar.gz"
}

// SyredArchiveName is the daemon-only release archive for p (.goreleaser.yaml syred-archive).
func SyredArchiveName(version string, p Platform) string {
	if p.OS == "windows" {
		return "syred_" + version + "_" + p.String() + ".zip"
	}
	return "syred_" + version + "_" + p.String() + ".tar.gz"
}

// ExeName is a binary's file name on p ("syred" -> "syred.exe" on Windows).
func ExeName(name string, p Platform) string {
	if p.OS == "windows" {
		return name + ".exe"
	}
	return name
}
