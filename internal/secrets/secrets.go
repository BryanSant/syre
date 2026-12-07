// Package secrets encrypts small secrets (vaulted subscription bundles, the
// orchestrator's LLM API key, forge tokens and similar) before they are written to the
// database, so a copied or backed-up syre.db does not leak them, and binds each sealed
// value to the record it belongs to, so a value copied into another row, another key or
// another kind of record does not open there.
//
// Values are sealed with AES-256-GCM under a 32-byte master key. The additional
// authenticated data names the record (its Binding: the kind of record and its stable
// identity), and the stored form repeats that name in the clear so a misplaced value is
// reported as such:
//
//	enc:v2:<kind>:<base64url(id)>:<base64(nonce || ciphertext)>
//
// This is the only format: anything else, including values written by older builds
// without a binding, is refused.
//
// The master key comes from $SYRE_SECRET_KEY (base64) when set, otherwise from a key
// file (default syre-secret.key next to the database) that is created with mode 0600 on
// first use and refused when other users can read it.
//
// This protects the database at rest. It does not protect against an attacker who can
// read the controller's files, since the key file lives beside the database unless the
// key is supplied through the environment.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// KeyEnv supplies the master key directly (base64 of 32 bytes), instead of a key file.
const KeyEnv = "SYRE_SECRET_KEY"

const prefix = "enc:v2:"

// adDomain starts every value's additional data, so a ciphertext made by this package
// for one purpose is never valid input to another use of the same key.
const adDomain = "syre/secrets/v2"

var (
	// ErrNotSealed means a stored value is not in the current sealed format.
	ErrNotSealed = errors.New("stored secret is not sealed in the current format")
	// ErrWrongRecord means a stored value was sealed for a different record (another
	// row, setting or kind of record) than the one it was read from.
	ErrWrongRecord = errors.New("stored secret does not belong to this record")
	// ErrUndecryptable means a value sealed for this record does not decrypt: the
	// secret key is wrong or was rotated, or the stored value was altered.
	ErrUndecryptable = errors.New("cannot decrypt stored secret: wrong or rotated secret key, or the stored value was altered")
	// ErrNoBinding means Seal or Open was called without naming the record.
	ErrNoBinding = errors.New("a sealed secret must be bound to a record")
)

// Record kinds. Each names one place a sealed value is stored; a value sealed for one
// kind never opens as another.
const (
	kindCredentialProfile = "credential_profile"
	kindAgentProfileMCP   = "agent_profile_mcp"
	kindSetting           = "setting"
	kindSecretSet         = "secret_set"
	kindRegistry          = "registry_credential"
	kindAlertSource       = "alert_source"
	kindBlobStore         = "blob_store"
)

// Binding names the record a sealed value belongs to: the kind of record and its
// stable identity (a primary key, never a renamable name). Make one with the
// constructors below; the zero Binding is refused.
type Binding struct {
	kind string
	id   string
}

// CredentialProfile binds a credential vault profile's encrypted_payload to the
// profile's id.
func CredentialProfile(id string) Binding { return Binding{kindCredentialProfile, id} }

// AgentProfileMCPSecrets binds an agent profile's mcp_secrets_encrypted to the
// profile's id.
func AgentProfileMCPSecrets(id string) Binding { return Binding{kindAgentProfileMCP, id} }

// Setting binds a value in the settings table to its key.
func Setting(key string) Binding { return Binding{kindSetting, key} }

// SecretSet binds an environment's secret set (its values, sealed as one) to the set's
// id.
func SecretSet(id string) Binding { return Binding{kindSecretSet, id} }

// RegistryCredential binds an external registry's credential (its secrets, sealed as
// one) to the registry's host.
func RegistryCredential(host string) Binding { return Binding{kindRegistry, host} }

// AlertSource binds an alert source's credentials (sealed as one) to the source's id.
func AlertSource(id string) Binding { return Binding{kindAlertSource, id} }

// BlobStore binds a credential of the hub's blob store in hub.toml ([blobs]) to the
// key that holds it ("secret_access_key", "session_token", "service_account").
func BlobStore(key string) Binding { return Binding{kindBlobStore, key} }

// String names the record, for errors and logs. It holds no secret material.
func (b Binding) String() string { return fmt.Sprintf("%s %q", b.kind, b.id) }

func (b Binding) check() error {
	if b.kind == "" || b.id == "" {
		return ErrNoBinding
	}
	return nil
}

// label is the binding as stored in the clear: the kind, then the id in unpadded
// base64url (ids and setting keys can contain ':').
func (b Binding) label() string {
	return b.kind + ":" + base64.RawURLEncoding.EncodeToString([]byte(b.id))
}

// additionalData is the binding as authenticated by the AEAD: length-prefixed fields,
// so no two bindings encode alike.
func (b Binding) additionalData() []byte {
	ad := make([]byte, 0, len(adDomain)+len(b.kind)+len(b.id)+3*binary.MaxVarintLen64)
	for _, f := range []string{adDomain, b.kind, b.id} {
		ad = binary.AppendUvarint(ad, uint64(len(f)))
		ad = append(ad, f...)
	}
	return ad
}

// parseLabel reads a stored label back into the binding it names.
func parseLabel(kind, id64 string) (Binding, bool) {
	id, err := base64.RawURLEncoding.DecodeString(id64)
	if err != nil || kind == "" || len(id) == 0 {
		return Binding{}, false
	}
	return Binding{kind, string(id)}, true
}

// Box seals and opens secrets with a master key.
type Box struct {
	aead cipher.AEAD
}

// New returns a Box for a 32-byte key.
func New(key []byte) (*Box, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("secret key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

// Load returns a Box using $SYRE_SECRET_KEY if set, otherwise the key in keyFile,
// creating that file (0600, parent directories 0700) with a fresh random key if it does
// not exist yet. A key file that other users can read, or that does not hold a valid
// key, is an error: the caller must not carry on with a different key.
func Load(keyFile string) (*Box, error) {
	if v := strings.TrimSpace(os.Getenv(KeyEnv)); v != "" {
		key, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return nil, fmt.Errorf("%s is not valid base64", KeyEnv)
		}
		return New(key)
	}
	if keyFile == "" {
		return nil, errors.New("no secret key file configured")
	}
	box, err := readKeyFile(keyFile)
	if !errors.Is(err, os.ErrNotExist) {
		return box, err
	}
	return createKeyFile(keyFile)
}

func readKeyFile(keyFile string) (*Box, error) {
	f, err := os.Open(keyFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return nil, fmt.Errorf("read secret key file: %w", err)
	}
	defer f.Close()
	if runtime.GOOS != "windows" {
		info, err := f.Stat()
		if err != nil {
			return nil, fmt.Errorf("read secret key file: %w", err)
		}
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			return nil, fmt.Errorf("secret key file %s is accessible by other users (mode %04o); run chmod 600 on it", keyFile, perm)
		}
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return nil, fmt.Errorf("read secret key file: %w", err)
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, fmt.Errorf("secret key file %s does not hold a base64 key", keyFile)
	}
	box, err := New(key)
	if err != nil {
		return nil, fmt.Errorf("secret key file %s: %w", keyFile, err)
	}
	return box, nil
}

// createKeyFile writes a fresh key to a private temporary file and links it into place,
// so keyFile never exists half-written, and a key file another process created first
// wins (the link fails and that file is read instead).
func createKeyFile(keyFile string) (*Box, error) {
	key := make([]byte, 32)
	_, _ = rand.Read(key) // never fails (crypto/rand panics instead)
	dir := filepath.Dir(keyFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create secret key directory: %w", err)
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(keyFile)+".tmp-*")
	if err != nil {
		return nil, fmt.Errorf("create secret key file: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	err = f.Chmod(0o600)
	if err == nil {
		_, err = f.WriteString(base64.StdEncoding.EncodeToString(key) + "\n")
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("write secret key file: %w", err)
	}
	if err := os.Link(tmp, keyFile); err != nil {
		if errors.Is(err, os.ErrExist) {
			return readKeyFile(keyFile)
		}
		return nil, fmt.Errorf("create secret key file: %w", err)
	}
	return New(key)
}

// Seal encrypts plaintext for the record b names. The empty string stays empty
// (meaning "not set").
func (b *Box) Seal(rec Binding, plaintext string) (string, error) {
	if err := rec.check(); err != nil {
		return "", err
	}
	if plaintext == "" {
		return "", nil
	}
	nonce := make([]byte, b.aead.NonceSize())
	_, _ = rand.Read(nonce) // never fails (crypto/rand panics instead)
	sealed := b.aead.Seal(nonce, nonce, []byte(plaintext), rec.additionalData())
	return prefix + rec.label() + ":" + base64.StdEncoding.EncodeToString(sealed), nil
}

// Open decrypts a value Seal produced for the record rec names. The empty string stays
// empty (meaning "not set"). A value in any other format is ErrNotSealed, one sealed
// for another record is ErrWrongRecord, and one that does not decrypt is
// ErrUndecryptable. No error includes the stored value or its plaintext.
func (b *Box) Open(rec Binding, stored string) (string, error) {
	if err := rec.check(); err != nil {
		return "", err
	}
	if stored == "" {
		return "", nil
	}
	rest, ok := strings.CutPrefix(stored, prefix)
	if !ok {
		return "", fmt.Errorf("%s: %w", rec, ErrNotSealed)
	}
	parts := strings.SplitN(rest, ":", 3)
	if len(parts) != 3 {
		return "", fmt.Errorf("%s: %w", rec, ErrNotSealed)
	}
	owner, ok := parseLabel(parts[0], parts[1])
	if !ok {
		return "", fmt.Errorf("%s: %w", rec, ErrNotSealed)
	}
	if owner != rec {
		return "", fmt.Errorf("%w: it was sealed for %s, read as %s", ErrWrongRecord, owner, rec)
	}
	raw, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return "", fmt.Errorf("%s: %w", rec, ErrNotSealed)
	}
	ns := b.aead.NonceSize()
	if len(raw) < ns+b.aead.Overhead() {
		return "", fmt.Errorf("%s: %w", rec, ErrUndecryptable)
	}
	pt, err := b.aead.Open(nil, raw[:ns], raw[ns:], rec.additionalData())
	if err != nil {
		return "", fmt.Errorf("%s: %w", rec, ErrUndecryptable)
	}
	return string(pt), nil
}

// IsSealed reports whether a stored value is in the sealed format (whatever record it
// is bound to).
func IsSealed(stored string) bool { return strings.HasPrefix(stored, prefix) }
