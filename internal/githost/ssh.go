package githost

import (
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"golang.org/x/crypto/ssh"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
)

// Git over SSH (docs/design/githost.md, "SSH"): the hub's SSH server (githostssh)
// authenticates a client's public key to a hubapi.Principal here. A machine signs in with its
// fleet identity, the transfer key pair its syred already has (the hub learned the
// public key from worker.hello); a person with a key they added under Settings →
// Devices (SSHKey, this domain's own table). MCP credentials have no SSH.

// SSHKey is a person's public key for git over SSH.
type SSHKey struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// PublicKey is "<type> <base64>", without a comment.
	PublicKey string `json:"public_key"`
	// Fingerprint is the key's OpenSSH SHA256 fingerprint ("SHA256:…").
	Fingerprint string `json:"fingerprint"`
	// AddedBy is the person who added it ("" with --no-auth).
	AddedBy    string    `json:"added_by,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at,omitzero"`
}

// Machines is what the domain needs of the fleet: a machine by reference (a mirror's
// target) and the machine whose fleet identity has a key (git over SSH).
type Machines interface {
	// Machine finds a machine by id, sid or name (an error wrapping ErrNotFound when
	// there is none).
	Machine(ctx context.Context, ref string) (fleet.Machine, error)
	// ByKey is the machine whose transfer key has the SSH fingerprint ("SHA256:…"); ok is
	// false for none (a removed machine's key is gone with it).
	ByKey(ctx context.Context, fingerprint string) (m fleet.Machine, ok bool, err error)
}

// SSHInfo is the hub's SSH server as people see it (Settings → Devices, the clone URLs).
type SSHInfo struct {
	// Listen is the address it listens on ("" when [git] ssh_listen is not set: off).
	Listen string `json:"listen,omitempty"`
	// Port is the port of Listen (0: off).
	Port int `json:"port,omitempty"`
	// HostKey is the server's public host key ("ssh-ed25519 AAAA…") and Fingerprint its
	// SHA256 fingerprint, which a client is asked to accept the first time.
	HostKey     string `json:"host_key,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

// SetSSH records the SSH server the hub started (its listener is bound).
func (s *Service) SetSSH(info SSHInfo) {
	s.mu.Lock()
	s.ssh = info
	s.mu.Unlock()
}

// SSH is the hub's SSH server (a zero Port: off).
func (s *Service) SSH() SSHInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ssh
}

// SSHPath is a hosted repo's path in an SSH URL ("/<project>/<repo>.git"), the URL path
// without its "/git" prefix.
func (s *Service) SSHPath(ctx context.Context, repoID string) (string, error) {
	p, err := s.URLPath(ctx, repoID)
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(p, "/git"), nil
}

// maxKeyName bounds an SSH key's name.
const maxKeyName = 100

// ParseSSHKey reads a public key as an authorized_keys line ("ssh-ed25519 AAAA… comment")
// and returns it normalized ("<type> <base64>"), its fingerprint and its comment. It takes
// ed25519, ECDSA, security-key and RSA keys of at least 2048 bits; not DSA, not
// certificates, not lines with options.
func ParseSSHKey(line string) (normalized, fingerprint, comment string, err error) {
	line = strings.TrimSpace(line)
	if line == "" || strings.ContainsAny(line, "\r\n") {
		return "", "", "", fmt.Errorf("%w: paste one public key, as one line of an authorized_keys file", ErrInvalid)
	}
	pub, comment, options, rest, perr := ssh.ParseAuthorizedKey([]byte(line))
	if perr != nil {
		return "", "", "", fmt.Errorf("%w: not an SSH public key (%s)", ErrInvalid, perr.Error())
	}
	if len(options) > 0 || len(strings.TrimSpace(string(rest))) > 0 {
		return "", "", "", fmt.Errorf("%w: a key with options, or more than one key", ErrInvalid)
	}
	switch pub.Type() {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoSKED25519, ssh.KeyAlgoSKECDSA256:
	case ssh.KeyAlgoRSA:
		ck, ok := pub.(ssh.CryptoPublicKey)
		if !ok {
			return "", "", "", fmt.Errorf("%w: unreadable RSA key", ErrInvalid)
		}
		rk, ok := ck.CryptoPublicKey().(*rsa.PublicKey)
		if !ok || rk.N.BitLen() < 2048 {
			return "", "", "", fmt.Errorf("%w: an RSA key needs at least 2048 bits", ErrInvalid)
		}
	default:
		return "", "", "", fmt.Errorf("%w: %s keys are not accepted (use ed25519, ECDSA or RSA)", ErrInvalid, pub.Type())
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))), ssh.FingerprintSHA256(pub), strings.TrimSpace(comment), nil
}

// cleanName is a key's name: printable, one line, bounded.
func cleanName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, name)
	name = strings.Join(strings.Fields(name), " ")
	if r := []rune(name); len(r) > maxKeyName {
		name = string(r[:maxKeyName])
	}
	return name
}

// AddSSHKey adds a person's public key (an authorized_keys line); name defaults to the
// key's comment. addedBy is who added it. A key another person or a machine's fleet
// identity has is refused.
func (s *Service) AddSSHKey(ctx context.Context, name, line, addedBy string) (SSHKey, error) {
	pub, fp, comment, err := ParseSSHKey(line)
	if err != nil {
		return SSHKey{}, err
	}
	if s.machines != nil {
		if m, ok, err := s.machines.ByKey(ctx, fp); err != nil {
			return SSHKey{}, err
		} else if ok {
			return SSHKey{}, fmt.Errorf("%w: this is machine %s's fleet key", ErrInvalid, m.Name)
		}
	}
	name = cleanName(name)
	if name == "" {
		name = cleanName(comment)
	}
	if name == "" {
		name = "SSH key"
	}
	k := SSHKey{ID: ids.UUID(), Name: name, PublicKey: pub, Fingerprint: fp, AddedBy: addedBy, CreatedAt: time.Now().UTC()}
	if err := s.store.AddSSHKey(ctx, k); err != nil {
		return SSHKey{}, err
	}
	s.logger.Info("ssh key added for git", "name", k.Name, "fingerprint", fp, "by", addedBy)
	return k, nil
}

// ListSSHKeys lists the people's SSH keys, oldest first.
func (s *Service) ListSSHKeys(ctx context.Context) ([]SSHKey, error) { return s.store.ListSSHKeys(ctx) }

// DeleteSSHKey removes a person's key: it signs nothing in from now on.
func (s *Service) DeleteSSHKey(ctx context.Context, id string) (SSHKey, error) {
	k, err := s.store.GetSSHKey(ctx, id)
	if err != nil {
		return SSHKey{}, err
	}
	if err := s.store.DeleteSSHKey(ctx, k.ID); err != nil {
		return SSHKey{}, err
	}
	s.logger.Info("ssh key removed", "name", k.Name, "fingerprint", k.Fingerprint)
	return k, nil
}

// PrincipalForKey is who a client presenting the public key with fingerprint is: the
// machine whose fleet identity it is, or the person who added it. Anything else is
// hubapi.ErrUnauthorized.
func (s *Service) PrincipalForKey(ctx context.Context, fingerprint string) (hubapi.Principal, error) {
	if s.machines != nil {
		m, ok, err := s.machines.ByKey(ctx, fingerprint)
		if err != nil {
			return hubapi.Principal{}, err
		}
		if ok {
			return hubapi.Principal{Kind: hubapi.PrincipalMachine, Name: m.Name, MachineID: m.ID}, nil
		}
	}
	k, err := s.store.SSHKeyByFingerprint(ctx, fingerprint)
	if errors.Is(err, ErrNotFound) {
		return hubapi.Principal{}, fmt.Errorf("%w: unknown key %s", hubapi.ErrUnauthorized, fingerprint)
	}
	if err != nil {
		return hubapi.Principal{}, err
	}
	if err := s.store.TouchSSHKey(ctx, k.ID, time.Now().UTC()); err != nil {
		s.logger.Debug("record an ssh key's use failed", "fingerprint", fingerprint, "err", err)
	}
	return hubapi.Principal{Kind: hubapi.PrincipalPerson, Name: "ssh key " + k.Name}, nil
}
