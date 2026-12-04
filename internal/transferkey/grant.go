package transferkey

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/BryanSant/syre/internal/hubkey"
	"github.com/BryanSant/syre/internal/protocol"
)

// MaxGrantTTL caps how long a grant is valid (design review decision 3).
const MaxGrantTTL = 10 * time.Minute

// clockSkew is how far a grant's issued_at may be ahead of the receiver's idea of the
// hub's time (Expect.Now): what is left of the skew after the offset is corrected for.
const clockSkew = 2 * time.Minute

// signingContext separates grant signatures from anything else the key could sign.
const signingContext = "syre-transfer-grant-v1\x00"

var destRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidDest reports whether s is a usable staging name: no separators, no "..".
func ValidDest(s string) bool { return destRe.MatchString(s) && s != "." && s != ".." }

// Errors a receiver (or the hub) refuses a grant with.
var (
	ErrBadSignature  = errors.New("the grant is not signed by this machine's hub")
	ErrExpired       = errors.New("the grant has expired")
	ErrNotYetValid   = errors.New("the grant is not valid yet")
	ErrWrongSender   = errors.New("the grant is for another sender")
	ErrWrongKey      = errors.New("the grant is for another sender key")
	ErrWrongReceiver = errors.New("the grant is for another receiver")
	ErrUsed          = errors.New("the grant was already used")
	ErrMalformed     = errors.New("malformed grant")
)

// Check validates the grant's own fields (not its signature or freshness).
func Check(g protocol.TransferGrant) error {
	switch {
	case !hubkey.ValidWorkerID(g.TransferID):
		return fmt.Errorf("%w: transfer id", ErrMalformed)
	case !hubkey.ValidHubID(g.HubID):
		return fmt.Errorf("%w: hub id", ErrMalformed)
	case !hubkey.ValidWorkerID(g.From) || !hubkey.ValidWorkerID(g.To) || g.From == g.To:
		return fmt.Errorf("%w: from/to", ErrMalformed)
	case len(g.SenderKey) < len("SHA256:")+40 || g.SenderKey[:7] != "SHA256:":
		return fmt.Errorf("%w: sender key", ErrMalformed)
	case g.Kind != protocol.TransferKindBundle && g.Kind != protocol.TransferKindWorktree && g.Kind != protocol.TransferKindFiles:
		return fmt.Errorf("%w: kind %q", ErrMalformed, g.Kind)
	case g.Encoding != protocol.TransferEncodingNone && g.Encoding != protocol.TransferEncodingZstd:
		return fmt.Errorf("%w: encoding %q", ErrMalformed, g.Encoding)
	case g.Kind == protocol.TransferKindBundle && g.Encoding != protocol.TransferEncodingNone:
		// Bundles are zlib packfiles already; compressing them again only costs CPU.
		return fmt.Errorf("%w: a bundle is sent with encoding none", ErrMalformed)
	case !ValidDest(g.Dest):
		return fmt.Errorf("%w: dest %q", ErrMalformed, g.Dest)
	case g.MaxBytes <= 0:
		return fmt.Errorf("%w: max_bytes", ErrMalformed)
	case g.IssuedAt.IsZero() || !g.NotAfter.After(g.IssuedAt) || g.NotAfter.Sub(g.IssuedAt) > MaxGrantTTL:
		return fmt.Errorf("%w: validity window", ErrMalformed)
	}
	return nil
}

// Sign signs g with the hub's grant key.
func Sign(sk ed25519.PrivateKey, g protocol.TransferGrant) (protocol.SignedTransferGrant, error) {
	g.IssuedAt, g.NotAfter = g.IssuedAt.UTC(), g.NotAfter.UTC()
	if err := Check(g); err != nil {
		return protocol.SignedTransferGrant{}, err
	}
	payload, err := json.Marshal(g, json.Deterministic(true))
	if err != nil {
		return protocol.SignedTransferGrant{}, err
	}
	sig := ed25519.Sign(sk, append([]byte(signingContext), payload...))
	return protocol.SignedTransferGrant{
		Payload:   base64.StdEncoding.EncodeToString(payload),
		Signature: base64.StdEncoding.EncodeToString(sig),
	}, nil
}

// Expect is what the receiver knows independently of the grant: the hub's key, its own
// identity, the sender its forced command names (--from) and the key that sender's
// peer line allows (sshd only ran the command because that key authenticated).
type Expect struct {
	HubKey    ed25519.PublicKey
	To        string
	From      string
	SenderKey string // "ssh-ed25519 AAAA..." from the peer line
	// Now is the hub's time now: the grant's issued_at and not_after are stamped by the
	// hub's clock, and the receiver's may be minutes off (SYR-Q73K8). A receiver passes
	// its local time plus its measured offset to the hub (internal/clockskew). Zero: the
	// local clock.
	Now time.Time
}

// Verify checks sg's signature and that it authorizes exactly this transfer now. It
// does not spend the grant: the receiver calls Ledger.Spend next.
func Verify(sg protocol.SignedTransferGrant, e Expect) (protocol.TransferGrant, error) {
	var g protocol.TransferGrant
	payload, err := base64.StdEncoding.DecodeString(sg.Payload)
	if err != nil {
		return g, ErrMalformed
	}
	sig, err := base64.StdEncoding.DecodeString(sg.Signature)
	if err != nil || len(e.HubKey) != ed25519.PublicKeySize ||
		!ed25519.Verify(e.HubKey, append([]byte(signingContext), payload...), sig) {
		return g, ErrBadSignature
	}
	if err := json.Unmarshal(payload, &g); err != nil {
		return g, ErrMalformed
	}
	if err := Check(g); err != nil {
		return g, err
	}
	now := e.Now
	if now.IsZero() {
		now = time.Now()
	}
	switch {
	case g.To != e.To:
		return g, ErrWrongReceiver
	case g.From != e.From:
		return g, ErrWrongSender
	case Fingerprint(e.SenderKey) == "" || Fingerprint(e.SenderKey) != g.SenderKey:
		return g, ErrWrongKey
	case !now.Before(g.NotAfter):
		return g, ErrExpired
	case g.IssuedAt.After(now.Add(clockSkew)):
		return g, ErrNotYetValid
	}
	return g, nil
}

// --- the receiver's single-use ledger ----------------------------------------

// Ledger records the transfer ids a receiver has accepted, one marker file each, so a
// grant is spent once even across the separate syred receive processes sshd starts.
type Ledger struct{ Dir string }

// LedgerFor is the ledger in stateDir.
func LedgerFor(stateDir string) Ledger { return Ledger{Dir: filepath.Join(stateDir, "transfer-used")} }

// Spend marks g used, failing with ErrUsed when it already was. Markers of grants that
// expired are pruned (a replay of one fails Verify anyway).
func (l Ledger) Spend(g protocol.TransferGrant, now time.Time) error {
	if !hubkey.ValidWorkerID(g.TransferID) {
		return ErrMalformed
	}
	if err := os.MkdirAll(l.Dir, 0o700); err != nil {
		return err
	}
	l.prune(now)
	f, err := os.OpenFile(filepath.Join(l.Dir, g.TransferID), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return ErrUsed
	}
	if err != nil {
		return err
	}
	_, werr := f.WriteString(g.NotAfter.UTC().Format(time.RFC3339Nano) + "\n")
	return errors.Join(werr, f.Close())
}

// prune drops markers older than any grant can live.
func (l Ledger) prune(now time.Time) {
	ents, err := os.ReadDir(l.Dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > MaxGrantTTL+2*clockSkew {
			_ = os.Remove(filepath.Join(l.Dir, e.Name()))
		}
	}
}
