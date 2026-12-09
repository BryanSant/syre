// Package transferkey holds the keys and grants of the fleet transfer channel
// (SYR-DRQAZ, docs/design/transfer-channel.md).
//
//   - Each syred has its own ed25519 SSH key pair in its state dir (DaemonKeyPath). The
//     private key never leaves the machine; the public key goes to the hub in
//     worker.hello.
//   - The hub authorizes one transfer at a time with a Grant: one sender key, one
//     receiver, an expiry of at most MaxGrantTTL, signed with the hub's own ed25519 grant
//     key (not its SSH key).
//   - The receiver (syred receive, run by sshd as the forced command of the sender's
//     peer line) checks the grant with Verify and spends it once in its Ledger.
package transferkey

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/hubkey"
	"github.com/BryanSant/syre/internal/install"
)

// KeyComment is the comment of a daemon's public key.
func KeyComment(workerID string) string { return "syre-peer:" + workerID }

// DaemonKeyPath is the private key of daemon workerID in stateDir (public key at
// path+".pub"). Keyed by worker id: identities on one account share a state dir.
func DaemonKeyPath(stateDir, workerID string) string {
	return filepath.Join(stateDir, "transfer-key-"+workerID)
}

// LoadOrCreate returns the daemon's public key, generating the pair the first time
// (private key readable only by this user).
func LoadOrCreate(stateDir, workerID string) (string, error) {
	if !hubkey.ValidWorkerID(workerID) {
		return "", fmt.Errorf("invalid worker id %q", workerID)
	}
	return hubkey.LoadOrCreate(DaemonKeyPath(stateDir, workerID), KeyComment(workerID))
}

// Rotate replaces the daemon's key pair and returns the new public key. The hub learns
// it on the next worker.hello.
func Rotate(stateDir, workerID string) (string, error) {
	if !hubkey.ValidWorkerID(workerID) {
		return "", fmt.Errorf("invalid worker id %q", workerID)
	}
	path := DaemonKeyPath(stateDir, workerID)
	for _, p := range []string{path + ".pub", path} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return hubkey.LoadOrCreate(path, KeyComment(workerID))
}

// Remove deletes the daemon's key pair (uninstall).
func Remove(stateDir, workerID string) error {
	path := DaemonKeyPath(stateDir, workerID)
	var errs []error
	for _, p := range []string{path, path + ".pub"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ParsePublicKey parses an "ssh-ed25519 AAAA... [comment]" line into the raw key.
func ParsePublicKey(line string) (ed25519.PublicKey, error) {
	f := strings.Fields(line)
	if len(f) < 2 || f[0] != "ssh-ed25519" {
		return nil, errors.New("not an ssh-ed25519 public key")
	}
	blob, err := base64.StdEncoding.DecodeString(f[1])
	if err != nil {
		return nil, errors.New("the public key is not valid base64")
	}
	typ, rest, ok := sshString(blob)
	if !ok || string(typ) != "ssh-ed25519" {
		return nil, errors.New("the public key blob is not ssh-ed25519")
	}
	key, rest, ok := sshString(rest)
	if !ok || len(rest) != 0 || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("malformed ssh-ed25519 public key")
	}
	return ed25519.PublicKey(key), nil
}

func sshString(b []byte) (s, rest []byte, ok bool) {
	if len(b) < 4 {
		return nil, nil, false
	}
	n := binary.BigEndian.Uint32(b)
	if uint64(len(b)-4) < uint64(n) {
		return nil, nil, false
	}
	return b[4 : 4+n], b[4+n:], true
}

// NormalizePublicKey validates line and returns it as "ssh-ed25519 <blob>" (no comment).
func NormalizePublicKey(line string) (string, error) {
	if _, err := ParsePublicKey(line); err != nil {
		return "", err
	}
	f := strings.Fields(line)
	return f[0] + " " + f[1], nil
}

// Fingerprint is the key's OpenSSH SHA256 fingerprint ("SHA256:..."), the form
// ssh-keygen -l prints; "" for an invalid key.
func Fingerprint(line string) string {
	if _, err := ParsePublicKey(line); err != nil {
		return ""
	}
	blob, _ := base64.StdEncoding.DecodeString(strings.Fields(line)[1])
	sum := sha256.Sum256(blob)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// --- the hub's grant key ------------------------------------------------------

// HubKeyPath is where a daemon keeps hubID's grant public key (from transfer.peers).
func HubKeyPath(stateDir, hubID string) string {
	return filepath.Join(stateDir, "transfer-hub-"+hubID+".pub")
}

// SaveHubKey stores hubID's grant public key (base64 raw ed25519) for syred receive.
func SaveHubKey(stateDir, hubID, pubB64 string) error {
	if !hubkey.ValidHubID(hubID) {
		return fmt.Errorf("invalid hub id %q", hubID)
	}
	if _, err := DecodeHubKey(pubB64); err != nil {
		return err
	}
	path := HubKeyPath(stateDir, hubID)
	if old, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(old)) == pubB64 {
		return nil
	}
	return install.WriteSecretFile(path, []byte(pubB64+"\n"))
}

// HubKeyIDs lists the hubs whose grant keys stateDir holds.
func HubKeyIDs(stateDir string) []string {
	if stateDir == "" {
		return nil
	}
	matches, _ := filepath.Glob(filepath.Join(stateDir, "transfer-hub-*.pub"))
	var out []string
	for _, m := range matches {
		id := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(m), "transfer-hub-"), ".pub")
		if hubkey.ValidHubID(id) {
			out = append(out, id)
		}
	}
	return out
}

// RemoveHubKeysExcept removes the grant key of every hub in stateDir that keep does not
// name, and returns the files it removed.
func RemoveHubKeysExcept(stateDir string, keep func(hubID string) bool) ([]string, error) {
	var removed []string
	var errs []error
	for _, id := range HubKeyIDs(stateDir) {
		if keep != nil && keep(id) {
			continue
		}
		p := HubKeyPath(stateDir, id)
		switch err := os.Remove(p); {
		case err == nil:
			removed = append(removed, p)
		case !errors.Is(err, os.ErrNotExist):
			errs = append(errs, err)
		}
	}
	return removed, errors.Join(errs...)
}

// LoadHubKey reads hubID's grant public key.
func LoadHubKey(stateDir, hubID string) (ed25519.PublicKey, error) {
	if !hubkey.ValidHubID(hubID) {
		return nil, fmt.Errorf("invalid hub id %q", hubID)
	}
	b, err := os.ReadFile(HubKeyPath(stateDir, hubID))
	if err != nil {
		return nil, err
	}
	return DecodeHubKey(strings.TrimSpace(string(b)))
}

// DecodeHubKey parses a base64 raw ed25519 public key.
func DecodeHubKey(s string) (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("invalid hub grant key")
	}
	return ed25519.PublicKey(b), nil
}

// EncodeHubKey renders pk for the wire and for HubKeyPath.
func EncodeHubKey(pk ed25519.PublicKey) string { return base64.StdEncoding.EncodeToString(pk) }

// LoadOrCreateSigner returns the hub's grant signing key at path (a raw ed25519 seed,
// readable only by the hub's user), generating it the first time. A key file open to
// other users is refused.
func LoadOrCreateSigner(path string) (ed25519.PrivateKey, error) {
	if b, err := os.ReadFile(path); err == nil {
		if err := hubkey.CheckKeyFileMode(path); err != nil {
			return nil, err
		}
		seed, derr := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
		if derr == nil && len(seed) == ed25519.SeedSize {
			return ed25519.NewKeyFromSeed(seed), nil
		}
		return nil, fmt.Errorf("%s is not a grant key", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	_, sk, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, err
	}
	if err := install.WriteSecretFile(path, []byte(base64.StdEncoding.EncodeToString(sk.Seed())+"\n")); err != nil {
		return nil, fmt.Errorf("write the grant key: %w", err)
	}
	return sk, nil
}
