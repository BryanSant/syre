package registry

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/gcpauth"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/ratelimit"
	"github.com/BryanSant/syre/internal/textutil"
)

// External registries (docs/design/registry.md, "External registries"). GHCR, Docker Hub,
// ECR and GAR all speak the OCI Distribution API and differ only in how a credential is
// obtained (plan section 4 item 3), so there is one client (internal/oci) and one
// credential source per registry host: Externals. The hub keeps each registry's secrets
// sealed with its secret key (never logged, never in a REST answer); it pushes the images
// pipeline runs built to the repositories a project names, and mints the pull-only
// credential a deploy target asks for when it pulls an external image a compose service
// pins.

// CredentialKind is how an external registry's credential is obtained.
type CredentialKind string

const (
	// CredentialGHCR: GitHub's registry (ghcr.io), signed in with a GitHub token: the one
	// stored for the registry, else the forge token store's for github.com.
	CredentialGHCR CredentialKind = "ghcr"
	// CredentialDockerHub: Docker Hub (docker.io), a user name and an access token, through
	// its token service.
	CredentialDockerHub CredentialKind = "dockerhub"
	// CredentialECR: AWS Elastic Container Registry; its password is minted by
	// GetAuthorizationToken (12 hours), signed with an access key.
	CredentialECR CredentialKind = "ecr"
	// CredentialGAR: Google Artifact Registry (and gcr.io); an OAuth access token (an
	// hour) minted from a service account's JSON key.
	CredentialGAR CredentialKind = "gar"
)

// CredentialKinds lists every kind.
var CredentialKinds = []CredentialKind{CredentialGHCR, CredentialDockerHub, CredentialECR, CredentialGAR}

// Valid reports whether k is a credential kind.
func (k CredentialKind) Valid() bool {
	switch k {
	case CredentialGHCR, CredentialDockerHub, CredentialECR, CredentialGAR:
		return true
	}
	return false
}

// ErrInvalid: a request the registry's settings refuse (a wrapped error says why).
var ErrInvalid = hubapi.NewError(hubapi.Invalid, "invalid registry request")

// NormalizeHost is a registry host as references name it: lower case, no scheme or path;
// Docker Hub's API names are docker.io.
func NormalizeHost(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	h = strings.TrimPrefix(strings.TrimPrefix(h, "https://"), "http://")
	h, _, _ = strings.Cut(h, "/")
	switch h {
	case "index.docker.io", "registry-1.docker.io", "registry.hub.docker.com":
		return oci.DockerHub
	}
	return h
}

// KindOfHost is the kind a registry host's name says ("" when it says none).
func KindOfHost(host string) CredentialKind {
	h := NormalizeHost(host)
	switch {
	case h == "ghcr.io":
		return CredentialGHCR
	case h == oci.DockerHub:
		return CredentialDockerHub
	case ecrRegion(h) != "":
		return CredentialECR
	case strings.HasSuffix(h, "-docker.pkg.dev") || h == "gcr.io" || strings.HasSuffix(h, ".gcr.io"):
		return CredentialGAR
	}
	return ""
}

// ecrRegion is the region of an ECR host (<account>.dkr.ecr.<region>.amazonaws.com).
func ecrRegion(host string) string {
	parts := strings.Split(host, ".")
	if len(parts) >= 6 && parts[1] == "dkr" && parts[2] == "ecr" && parts[4] == "amazonaws" {
		return parts[3]
	}
	return ""
}

// ExternalRegistry is an external registry's credential as people see it: never a
// secret, only whether one is stored.
type ExternalRegistry struct {
	Host string         `json:"host"`
	Kind CredentialKind `json:"kind"`
	// Username is Docker Hub's (or GHCR's) user name.
	Username string `json:"username,omitempty"`
	// AccessKeyID and Region are ECR's (the key id is not a secret).
	AccessKeyID string `json:"access_key_id,omitempty"`
	Region      string `json:"region,omitempty"`
	// ClientEmail is GAR's service account.
	ClientEmail string `json:"client_email,omitempty"`
	// FromEnvironment: ECR's access key or GAR's key file is read from the hub's
	// environment (AWS_ACCESS_KEY_ID…, GOOGLE_APPLICATION_CREDENTIALS) when it is used.
	FromEnvironment bool `json:"from_environment,omitzero"`
	// HasSecret: a token, secret key or JSON key is stored (sealed).
	HasSecret  bool       `json:"has_secret"`
	LastError  string     `json:"last_error,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitzero"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

// ExternalRecord is a stored external registry: its view and its sealed secrets.
type ExternalRecord struct {
	ExternalRegistry
	Sealed string
}

// CredentialInput sets an external registry's credential. Secrets left empty keep the
// stored ones (a form that does not show them can change the user name alone).
type CredentialInput struct {
	// Kind is the registry's kind ("": from its host's name).
	Kind     CredentialKind `json:"kind,omitempty"`
	Username string         `json:"username,omitempty"`
	// Token is GHCR's or Docker Hub's token.
	Token string `json:"token,omitempty"`
	// ECR: an access key (or FromEnvironment), and the region when the host does not say.
	AccessKeyID     string `json:"access_key_id,omitempty"`
	SecretAccessKey string `json:"secret_access_key,omitempty"`
	SessionToken    string `json:"session_token,omitempty"`
	Region          string `json:"region,omitempty"`
	// ServiceAccountJSON is GAR's service account key (or FromEnvironment).
	ServiceAccountJSON string `json:"service_account_json,omitempty"`
	FromEnvironment    bool   `json:"from_environment,omitzero"`
}

// sealedSecrets are an external registry's secrets, sealed as one JSON value.
type sealedSecrets struct {
	Token              string `json:"token,omitempty"`
	SecretAccessKey    string `json:"secret_access_key,omitempty"`
	SessionToken       string `json:"session_token,omitempty"`
	ServiceAccountJSON string `json:"service_account_json,omitempty"`
}

func (s sealedSecrets) empty() bool { return s == sealedSecrets{} }

// PushState is where a push of an image to an external registry is.
type PushState string

const (
	PushQueued  PushState = "queued"
	PushPushing PushState = "pushing"
	PushPushed  PushState = "pushed"
	PushFailed  PushState = "failed"
)

// Valid reports whether s is a push state.
func (s PushState) Valid() bool {
	switch s {
	case PushQueued, PushPushing, PushPushed, PushFailed:
		return true
	}
	return false
}

// PushTarget is a repository of an external registry a project's pipeline image is
// pushed to after every passed run on the default branch, tagged with its commit.
type PushTarget struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	// Image is the pipeline's image ([[image]] name).
	Image string `json:"image"`
	// Repository is where it goes: "ghcr.io/acme/api" (host and repository, no tag).
	Repository string    `json:"repository"`
	CreatedBy  string    `json:"created_by,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// ImagePush is one image pushed (or to push) to a target.
type ImagePush struct {
	ID        string `json:"id"`
	TargetID  string `json:"target_id"`
	ProjectID string `json:"project_id"`
	RunID     string `json:"run_id"`
	RunSID    string `json:"run_sid,omitempty"`
	Image     string `json:"image"`
	// Commit is the tag (the run's commit); Digest, MediaType and Size the root manifest's.
	Commit    string `json:"commit"`
	Digest    string `json:"digest"`
	MediaType string `json:"media_type"`
	Size      int64  `json:"size"`
	// Destination is the reference pushed: "<repository>:<commit>".
	Destination string     `json:"destination"`
	State       PushState  `json:"state"`
	Attempts    int        `json:"attempts"`
	NextAt      time.Time  `json:"next_at"`
	Error       string     `json:"error,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	FinishedAt  *time.Time `json:"finished_at,omitzero"`
}

// ImagePushFilter selects pushes, newest first.
type ImagePushFilter struct {
	ProjectID string
	TargetID  string
	Limit     int
}

// ExternalStore keeps the external registries' credentials, the push targets and the
// pushes (registrysql, the registry's own tables). Errors wrap ErrNotFound for what does
// not exist.
type ExternalStore interface {
	PutExternal(ctx context.Context, r ExternalRecord) error
	GetExternal(ctx context.Context, host string) (ExternalRecord, error)
	ListExternals(ctx context.Context) ([]ExternalRecord, error)
	DeleteExternal(ctx context.Context, host string) error
	// NoteExternal records a use: its error ("" none) and when.
	NoteExternal(ctx context.Context, host, lastError string, at time.Time) error

	CreatePushTarget(ctx context.Context, t PushTarget) error
	GetPushTarget(ctx context.Context, id string) (PushTarget, error)
	// ListPushTargets lists a project's targets (every project's for "").
	ListPushTargets(ctx context.Context, projectID string) ([]PushTarget, error)
	// DeletePushTarget deletes a target and its pushes.
	DeletePushTarget(ctx context.Context, id string) error
	// QueuePush records a push; false when the target has one of the run already.
	QueuePush(ctx context.Context, p ImagePush) (bool, error)
	// DuePushes are queued pushes due by now, oldest first.
	DuePushes(ctx context.Context, now time.Time, limit int) ([]ImagePush, error)
	UpdatePush(ctx context.Context, p ImagePush) error
	GetPush(ctx context.Context, id string) (ImagePush, error)
	ListPushes(ctx context.Context, f ImagePushFilter) ([]ImagePush, error)
	// RequeuePushing puts pushes a stopped hub left pushing back in the queue.
	RequeuePushing(ctx context.Context, at time.Time) error
	// DeleteProjectExternal deletes a project's targets and pushes.
	DeleteProjectExternal(ctx context.Context, projectID string) error
}

// Sealer seals and opens an external registry's secrets, bound to its host (the hub's
// secret key).
type Sealer interface {
	Seal(host, plaintext string) (string, error)
	Open(host, sealed string) (string, error)
}

// ForgeTokens is the forge token store GHCR's credential falls back to: a host's token
// (github.com's, or a GitHub Enterprise host's).
type ForgeTokens interface {
	Token(ctx context.Context, host string) (string, error)
}

// Updates tells browsers about pushes (a fleet.update of kind "registry_push").
type Updates interface {
	Broadcast(kind protocol.FleetKind, item any)
}

// ExternalDeps is what Externals is built from.
type ExternalDeps struct {
	Store    ExternalStore
	Sealer   Sealer
	Tokens   ForgeTokens
	Projects Projects
	// Blobs and Keeper are the hub's blob store and collector (nil Blobs: the hub pushes
	// nothing; it has no images).
	Blobs  blob.Store
	Keeper Keeper
	// HTTP sends registry, token-service, ECR and Google requests (nil: a client that
	// keeps to the rate limits the APIs announce).
	HTTP *http.Client
	// Getenv reads the hub's environment (nil: os.Getenv); ReadFile a key file it names
	// (nil: os.ReadFile).
	Getenv   func(string) string
	ReadFile func(string) ([]byte, error)
	// ECREndpoint is ECR's API URL for a region (nil: https://api.ecr.<region>.amazonaws.com/).
	ECREndpoint func(region string) string
	// PlainHTTP says a registry is spoken to over http:// (nil: loopback only).
	PlainHTTP func(registry string) bool
	Updates   Updates
	Logger    *slog.Logger
	Now       func() time.Time
}

// Externals is the registry domain's contract for external registries: the credential
// source of every external registry (oci.CredentialSource), the pull credentials deploy
// targets ask for, and the pushes of pipeline images (registryapi's routes, the deploy
// domain and the composition root call these methods only).
type Externals struct {
	store    ExternalStore
	sealer   Sealer
	tokens   ForgeTokens
	projects Projects
	blobs    blob.Store
	keeper   Keeper
	http     *http.Client
	getenv   func(string) string
	readFile func(string) ([]byte, error)
	ecrURL   func(region string) string
	plain    func(string) bool
	updates  Updates
	logger   *slog.Logger
	now      func() time.Time
	kick     chan struct{}

	mu     sync.Mutex
	minted map[string]minted // host → a minted credential (ECR, GAR)
}

// minted is a credential minted from a stored one, and when it expires.
type minted struct {
	cred    oci.Credential
	expires time.Time
}

// NewExternals builds Externals.
func NewExternals(d ExternalDeps) *Externals {
	e := &Externals{store: d.Store, sealer: d.Sealer, tokens: d.Tokens, projects: d.Projects, blobs: d.Blobs, keeper: d.Keeper,
		http: d.HTTP, getenv: d.Getenv, readFile: d.ReadFile, ecrURL: d.ECREndpoint, plain: d.PlainHTTP, updates: d.Updates,
		logger: cmp.Or(d.Logger, slog.Default()), now: d.Now, kick: make(chan struct{}, 1), minted: map[string]minted{}}
	if e.http == nil {
		e.http = &http.Client{Transport: ratelimit.NewTransport(nil, ratelimit.DefaultMaxWait)}
	}
	if e.getenv == nil {
		e.getenv = os.Getenv
	}
	if e.readFile == nil {
		e.readFile = os.ReadFile
	}
	if e.ecrURL == nil {
		e.ecrURL = func(region string) string { return "https://api.ecr." + region + ".amazonaws.com/" }
	}
	if e.keeper == nil {
		e.keeper = noKeeper{}
	}
	if e.now == nil {
		e.now = time.Now
	}
	return e
}

// client is an OCI client signing in with Externals' credentials.
func (e *Externals) client() *oci.Client {
	return &oci.Client{HTTP: e.http, Credentials: e, PlainHTTP: e.plain, UserAgent: "syre"}
}

// --- credentials ------------------------------------------------------------------

// Registries lists the external registries with a stored credential, by host.
func (e *Externals) Registries(ctx context.Context) ([]ExternalRegistry, error) {
	recs, err := e.store.ListExternals(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ExternalRegistry, len(recs))
	for i, r := range recs {
		out[i] = r.ExternalRegistry
	}
	return out, nil
}

// Registry returns an external registry's credential (without its secrets).
func (e *Externals) Registry(ctx context.Context, host string) (ExternalRegistry, error) {
	r, err := e.store.GetExternal(ctx, NormalizeHost(host))
	return r.ExternalRegistry, err
}

// SetCredential stores host's credential, sealed. What a kind needs: GHCR a token (or
// none: the forge token store's), Docker Hub a user name and token, ECR an access key
// (or the hub's environment), GAR a service account JSON key (or the hub's environment).
func (e *Externals) SetCredential(ctx context.Context, host string, in CredentialInput) (ExternalRegistry, error) {
	host = NormalizeHost(host)
	if host == "" || strings.ContainsAny(host, " /@") {
		return ExternalRegistry{}, fmt.Errorf("%w: %q is not a registry host", ErrInvalid, host)
	}
	kind := cmp.Or(in.Kind, KindOfHost(host))
	if !kind.Valid() {
		return ExternalRegistry{}, fmt.Errorf("%w: say which kind of registry %s is (%s)", ErrInvalid, host, kindList())
	}
	now := e.now().UTC()
	rec, err := e.store.GetExternal(ctx, host)
	switch {
	case errors.Is(err, ErrNotFound):
		rec = ExternalRecord{ExternalRegistry: ExternalRegistry{Host: host, CreatedAt: now}}
	case err != nil:
		return ExternalRegistry{}, err
	}
	var sec sealedSecrets
	if rec.Sealed != "" && rec.Kind == kind {
		if sec, err = e.open(host, rec.Sealed); err != nil {
			return ExternalRegistry{}, err
		}
	}
	keep := rec.Kind == kind
	rec.Kind, rec.UpdatedAt, rec.LastError = kind, now, ""
	set := func(dst *string, v string) {
		if v = strings.TrimSpace(v); v != "" {
			*dst = v
		}
	}
	if !keep {
		rec.Username, rec.AccessKeyID, rec.Region, rec.ClientEmail, rec.FromEnvironment = "", "", "", "", false
	}
	switch kind {
	case CredentialGHCR:
		set(&rec.Username, in.Username)
		set(&sec.Token, in.Token)
	case CredentialDockerHub:
		set(&rec.Username, in.Username)
		set(&sec.Token, in.Token)
		if rec.Username == "" || sec.Token == "" {
			return ExternalRegistry{}, fmt.Errorf("%w: Docker Hub needs a user name and an access token", ErrInvalid)
		}
	case CredentialECR:
		rec.FromEnvironment = in.FromEnvironment
		set(&rec.Region, in.Region)
		if r := ecrRegion(host); r != "" {
			rec.Region = r
		}
		if rec.Region == "" {
			return ExternalRegistry{}, fmt.Errorf("%w: ECR needs its region (the host %s does not say)", ErrInvalid, host)
		}
		if in.FromEnvironment {
			rec.AccessKeyID, sec = "", sealedSecrets{}
			break
		}
		if in.AccessKeyID != "" && in.AccessKeyID != rec.AccessKeyID {
			sec = sealedSecrets{} // another key: its secret is not the old one's
		}
		set(&rec.AccessKeyID, in.AccessKeyID)
		set(&sec.SecretAccessKey, in.SecretAccessKey)
		set(&sec.SessionToken, in.SessionToken)
		if rec.AccessKeyID == "" || sec.SecretAccessKey == "" {
			return ExternalRegistry{}, fmt.Errorf("%w: ECR needs an access key id and secret access key, or from_environment", ErrInvalid)
		}
	case CredentialGAR:
		rec.FromEnvironment = in.FromEnvironment
		if in.FromEnvironment {
			rec.ClientEmail, sec = "", sealedSecrets{}
			break
		}
		if in.ServiceAccountJSON != "" {
			k, err := gcpauth.ParseServiceAccount([]byte(in.ServiceAccountJSON))
			if err != nil {
				return ExternalRegistry{}, fmt.Errorf("%w: %w", ErrInvalid, err)
			}
			rec.ClientEmail, sec.ServiceAccountJSON = k.ClientEmail, in.ServiceAccountJSON
		}
		if sec.ServiceAccountJSON == "" {
			return ExternalRegistry{}, fmt.Errorf("%w: GAR needs a service account JSON key, or from_environment", ErrInvalid)
		}
	}
	rec.HasSecret = !sec.empty()
	rec.Sealed = ""
	if rec.HasSecret {
		raw, err := json.Marshal(sec)
		if err != nil {
			return ExternalRegistry{}, err
		}
		if rec.Sealed, err = e.sealer.Seal(host, string(raw)); err != nil {
			return ExternalRegistry{}, fmt.Errorf("seal %s's credential: %w", host, err)
		}
	}
	if err := e.store.PutExternal(ctx, rec); err != nil {
		return ExternalRegistry{}, err
	}
	e.forget(host)
	e.logger.Info("external registry credential set", "host", host, "kind", kind)
	return rec.ExternalRegistry, nil
}

func kindList() string {
	s := make([]string, len(CredentialKinds))
	for i, k := range CredentialKinds {
		s[i] = string(k)
	}
	return strings.Join(s, ", ")
}

// DeleteCredential forgets host's credential.
func (e *Externals) DeleteCredential(ctx context.Context, host string) error {
	host = NormalizeHost(host)
	if err := e.store.DeleteExternal(ctx, host); err != nil {
		return err
	}
	e.forget(host)
	return nil
}

// CheckCredential signs in to host's registry with its credential (GET /v2/) and
// records the outcome.
func (e *Externals) CheckCredential(ctx context.Context, host string) (ExternalRegistry, error) {
	host = NormalizeHost(host)
	if _, err := e.store.GetExternal(ctx, host); err != nil {
		return ExternalRegistry{}, err
	}
	e.forget(host)
	err := e.client().Ping(ctx, host)
	e.note(ctx, host, err)
	r, gerr := e.store.GetExternal(ctx, host)
	return r.ExternalRegistry, cmp.Or(err, gerr)
}

func (e *Externals) note(ctx context.Context, host string, err error) {
	msg := ""
	if err != nil {
		msg = textutil.EllipsizeBytes(err.Error(), 500)
	}
	if nerr := e.store.NoteExternal(ctx, host, msg, e.now().UTC()); nerr != nil && !errors.Is(nerr, ErrNotFound) {
		e.logger.Warn("record an external registry's use failed", "host", host, "err", nerr)
	}
}

func (e *Externals) open(host, sealed string) (sealedSecrets, error) {
	plain, err := e.sealer.Open(host, sealed)
	if err != nil {
		return sealedSecrets{}, fmt.Errorf("open %s's credential: %w", host, err)
	}
	var sec sealedSecrets
	if err := json.Unmarshal([]byte(plain), &sec); err != nil {
		return sealedSecrets{}, fmt.Errorf("read %s's credential: %w", host, err)
	}
	return sec, nil
}

func (e *Externals) forget(host string) {
	e.mu.Lock()
	delete(e.minted, host)
	e.mu.Unlock()
}

// mintMargin is how long before it expires a minted credential is minted again.
const mintMargin = 5 * time.Minute

// Credential is the credential the hub signs in to registry with (oci.CredentialSource):
// ok false for a registry it knows no credential of (anonymous). ECR's and GAR's are
// minted from the stored secret and kept until shortly before they expire.
func (e *Externals) Credential(ctx context.Context, registry string) (oci.Credential, bool, error) {
	cred, _, ok, err := e.credential(ctx, registry)
	return cred, ok, err
}

// credential is Credential with when it expires (zero: a stored one, no expiry known).
func (e *Externals) credential(ctx context.Context, registry string) (oci.Credential, time.Time, bool, error) {
	host := NormalizeHost(registry)
	rec, err := e.store.GetExternal(ctx, host)
	if errors.Is(err, ErrNotFound) {
		if host == "ghcr.io" {
			return e.ghcr(ctx, ExternalRecord{ExternalRegistry: ExternalRegistry{Host: host, Kind: CredentialGHCR}})
		}
		return oci.Credential{}, time.Time{}, false, nil
	}
	if err != nil {
		return oci.Credential{}, time.Time{}, false, err
	}
	switch rec.Kind {
	case CredentialGHCR:
		return e.ghcr(ctx, rec)
	case CredentialDockerHub:
		sec, err := e.open(host, rec.Sealed)
		if err != nil {
			return oci.Credential{}, time.Time{}, false, err
		}
		return oci.Credential{Username: rec.Username, Password: sec.Token}, time.Time{}, true, nil
	case CredentialECR, CredentialGAR:
		e.mu.Lock()
		m, ok := e.minted[host]
		e.mu.Unlock()
		if ok && e.now().Before(m.expires.Add(-mintMargin)) {
			return m.cred, m.expires, true, nil
		}
		if m, err = e.mint(ctx, rec); err != nil {
			e.note(ctx, host, err)
			return oci.Credential{}, time.Time{}, false, err
		}
		e.mu.Lock()
		e.minted[host] = m
		e.mu.Unlock()
		return m.cred, m.expires, true, nil
	}
	return oci.Credential{}, time.Time{}, false, fmt.Errorf("registry %s has an unknown kind %q", host, rec.Kind)
}

// ghcr is GHCR's credential: its stored token, else the forge token store's GitHub token.
func (e *Externals) ghcr(ctx context.Context, rec ExternalRecord) (oci.Credential, time.Time, bool, error) {
	user := cmp.Or(rec.Username, "syre")
	if rec.Sealed != "" {
		sec, err := e.open(rec.Host, rec.Sealed)
		if err != nil {
			return oci.Credential{}, time.Time{}, false, err
		}
		if sec.Token != "" {
			return oci.Credential{Username: user, Password: sec.Token}, time.Time{}, true, nil
		}
	}
	if e.tokens == nil {
		return oci.Credential{}, time.Time{}, false, nil
	}
	tok, err := e.tokens.Token(ctx, "github.com")
	if err != nil || tok == "" {
		return oci.Credential{}, time.Time{}, false, nil //nolint:nilerr // no GitHub token: GHCR is read anonymously
	}
	return oci.Credential{Username: user, Password: tok}, time.Time{}, true, nil
}

// mint mints ECR's or GAR's registry credential from what is stored (or the hub's
// environment).
func (e *Externals) mint(ctx context.Context, rec ExternalRecord) (minted, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var sec sealedSecrets
	if rec.Sealed != "" {
		var err error
		if sec, err = e.open(rec.Host, rec.Sealed); err != nil {
			return minted{}, err
		}
	}
	switch rec.Kind {
	case CredentialECR:
		key := awsKey{AccessKeyID: rec.AccessKeyID, SecretAccessKey: sec.SecretAccessKey, SessionToken: sec.SessionToken}
		if rec.FromEnvironment {
			key = awsKey{AccessKeyID: e.getenv("AWS_ACCESS_KEY_ID"), SecretAccessKey: e.getenv("AWS_SECRET_ACCESS_KEY"),
				SessionToken: e.getenv("AWS_SESSION_TOKEN")}
		}
		return e.ecrToken(ctx, rec.Region, key)
	case CredentialGAR:
		raw := []byte(sec.ServiceAccountJSON)
		if rec.FromEnvironment {
			path := e.getenv("GOOGLE_APPLICATION_CREDENTIALS")
			if path == "" {
				return minted{}, errors.New("GOOGLE_APPLICATION_CREDENTIALS is not set in the hub's environment")
			}
			b, err := e.readFile(path)
			if err != nil {
				return minted{}, fmt.Errorf("read the service account key GOOGLE_APPLICATION_CREDENTIALS names: %w", err)
			}
			raw = b
		}
		return e.garToken(ctx, raw)
	case CredentialGHCR, CredentialDockerHub:
	}
	return minted{}, fmt.Errorf("a %s credential is not minted", rec.Kind)
}

// PullCredential is what a deploy target pulls reference with (an external image a
// compose service pins): a token for that repository with pull access only where the
// registry hands such tokens out (GHCR, Docker Hub, GAR), else the minted credential
// (ECR, 12 hours), and when to ask again. ok is false for an image anyone may pull. The
// hub's own secrets (a GitHub token, an access key) never leave the hub.
func (e *Externals) PullCredential(ctx context.Context, reference string) (oci.Credential, time.Time, bool, error) {
	ref, err := oci.ParseReference(reference)
	if err != nil {
		return oci.Credential{}, time.Time{}, false, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	cred, expires, ok, err := e.client().PullCredential(ctx, ref)
	e.note(ctx, NormalizeHost(ref.Registry), err)
	if err != nil || !ok {
		return oci.Credential{}, time.Time{}, false, err
	}
	if expires.IsZero() {
		// The registry took the source's own credential (ECR's minted password): it
		// lives as long as that, or an hour for a stored one.
		_, srcExpires, _, _ := e.credential(ctx, ref.Registry) //nolint:errcheck // asked just now: an error was returned above
		expires = cmp.Or(srcExpires, e.now().Add(time.Hour))
	}
	return cred, expires, true, nil
}

// --- push targets and pushes --------------------------------------------------------

// ValidPushRepository checks a push target's repository: host/repository, no tag or
// digest.
func ValidPushRepository(repo string) (oci.Reference, error) {
	ref, err := oci.ParseReference(strings.TrimSpace(repo) + ":latest")
	if err != nil {
		return oci.Reference{}, fmt.Errorf("%w: %q is not a registry repository (host/name, no tag): %w", ErrInvalid, repo, err)
	}
	return ref, nil
}

// AddPushTarget pushes a project's pipeline image to repo after every passed run on
// the default branch.
func (e *Externals) AddPushTarget(ctx context.Context, projectID, image, repo, by string) (PushTarget, error) {
	image = strings.TrimSpace(image)
	if image == "" || strings.Contains(image, "/") || oci.ValidRepository(image) != nil {
		return PushTarget{}, fmt.Errorf("%w: %q is not a pipeline image name ([[image]] name)", ErrInvalid, image)
	}
	ref, err := ValidPushRepository(repo)
	if err != nil {
		return PushTarget{}, err
	}
	if e.blobs == nil {
		return PushTarget{}, fmt.Errorf("%w: this hub has no blob store, so no images to push", ErrInvalid)
	}
	ref.Registry = NormalizeHost(ref.Registry)
	t := PushTarget{ID: newID(), ProjectID: projectID, Image: image, Repository: ref.Registry + "/" + ref.Repository, CreatedBy: by,
		CreatedAt: e.now().UTC()}
	if err := e.store.CreatePushTarget(ctx, t); err != nil {
		return PushTarget{}, err
	}
	return t, nil
}

// PushTargets lists a project's push targets.
func (e *Externals) PushTargets(ctx context.Context, projectID string) ([]PushTarget, error) {
	return e.store.ListPushTargets(ctx, projectID)
}

// PushTarget returns a push target.
func (e *Externals) PushTarget(ctx context.Context, id string) (PushTarget, error) {
	return e.store.GetPushTarget(ctx, id)
}

// DeletePushTarget stops pushing to a target (its pushes are forgotten; what was pushed
// stays in the registry).
func (e *Externals) DeletePushTarget(ctx context.Context, id string) error {
	return e.store.DeletePushTarget(ctx, id)
}

// Pushes lists pushes, newest first.
func (e *Externals) Pushes(ctx context.Context, f ImagePushFilter) ([]ImagePush, error) {
	return e.store.ListPushes(ctx, f)
}

// FindProject resolves a project by id, sid, key or name.
func (e *Externals) FindProject(ctx context.Context, ref string) (Project, error) {
	all, err := e.projects.Projects(ctx)
	if err != nil {
		return Project{}, err
	}
	ref = strings.TrimSpace(ref)
	keys := ProjectKeys(all)
	for _, p := range all {
		if ref == p.ID || ref == p.SID || ref == keys[p.ID] || strings.EqualFold(ref, p.Name) {
			return p, nil
		}
	}
	return Project{}, fmt.Errorf("%w: project %s", ErrNotFound, ref)
}

// GetPush returns a push.
func (e *Externals) GetPush(ctx context.Context, id string) (ImagePush, error) {
	return e.store.GetPush(ctx, id)
}

// RetryPush queues a failed push again now.
func (e *Externals) RetryPush(ctx context.Context, p ImagePush) (ImagePush, error) {
	if p.State != PushFailed {
		return p, fmt.Errorf("%w: push %s is %s", ErrInvalid, p.ID, p.State)
	}
	p.State, p.Attempts, p.NextAt, p.UpdatedAt, p.FinishedAt = PushQueued, 0, e.now().UTC(), e.now().UTC(), nil
	if err := e.store.UpdatePush(ctx, p); err != nil {
		return p, err
	}
	e.Kick()
	return p, nil
}

// QueueImage queues the pushes of one image a passed run on the default branch built:
// one per target of the project naming it. Queuing again (an event redelivered) adds
// nothing.
func (e *Externals) QueueImage(ctx context.Context, projectID, runID, runSID, commit string, img oci.Descriptor, name string) (int, error) {
	if projectID == "" || commit == "" || name == "" {
		return 0, nil
	}
	targets, err := e.store.ListPushTargets(ctx, projectID)
	if err != nil {
		return 0, err
	}
	now := e.now().UTC()
	n := 0
	for _, t := range targets {
		if t.Image != name {
			continue
		}
		p := ImagePush{ID: newID(), TargetID: t.ID, ProjectID: projectID, RunID: runID, RunSID: runSID, Image: name, Commit: commit,
			Digest: string(img.Digest), MediaType: img.MediaType, Size: img.Size, Destination: t.Repository + ":" + commit,
			State: PushQueued, NextAt: now, CreatedAt: now, UpdatedAt: now}
		added, err := e.store.QueuePush(ctx, p)
		if err != nil {
			return n, err
		}
		if added {
			n++
			e.broadcast(p)
		}
	}
	if n > 0 {
		e.Kick()
	}
	return n, nil
}

// OnRunFinished queues the pushes of a passed run's images on its repo's default
// branch (what was merged is what is published).
func (e *Externals) OnRunFinished(ctx context.Context, _ events.Meta, ev pipeline.RunFinished) error {
	if !ev.Passed() || !ev.DefaultBranch || len(ev.Images) == 0 {
		return nil
	}
	for _, im := range ev.Images {
		root := oci.Descriptor{MediaType: im.MediaType, Digest: blob.Digest(im.Digest), Size: im.ManifestSize}
		if _, err := e.QueueImage(ctx, ev.ProjectID, ev.RunID, ev.RunSID, ev.SHA, root, im.Name); err != nil {
			return err
		}
	}
	return nil
}

// OnProjectDeleted forgets a deleted project's push targets and pushes.
func (e *Externals) OnProjectDeleted(ctx context.Context, _ events.Meta, ev events.ProjectDeleted) error {
	if ev.ProjectID == "" {
		return nil
	}
	return e.store.DeleteProjectExternal(ctx, ev.ProjectID)
}

// Kick asks the push loop to look now.
func (e *Externals) Kick() {
	select {
	case e.kick <- struct{}{}:
	default:
	}
}

// Push backoff: a failed push is tried again after a minute, doubling to an hour, at
// most maxPushAttempts times; a registry's rate limit waits until it ends.
const (
	pushEvery       = 10 * time.Second
	maxPushAttempts = 8
	pushBackoffMax  = time.Hour
)

// RunPushes pushes queued images until ctx ends, one at a time.
func (e *Externals) RunPushes(ctx context.Context) {
	if err := e.store.RequeuePushing(ctx, e.now().UTC()); err != nil {
		e.logger.Warn("requeue the pushes a stopped hub left failed", "err", err)
	}
	t := time.NewTicker(pushEvery)
	defer t.Stop()
	for {
		e.PushDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-e.kick:
		}
	}
}

// PushDue pushes every queued push that is due.
func (e *Externals) PushDue(ctx context.Context) {
	due, err := e.store.DuePushes(ctx, e.now().UTC(), 20)
	if err != nil {
		e.logger.Warn("list due pushes failed", "err", err)
		return
	}
	for _, p := range due {
		if ctx.Err() != nil {
			return
		}
		e.pushOne(ctx, p)
	}
}

func (e *Externals) pushOne(ctx context.Context, p ImagePush) {
	p.State, p.UpdatedAt = PushPushing, e.now().UTC()
	if err := e.store.UpdatePush(ctx, p); err != nil {
		e.logger.Warn("record a push failed", "push", p.ID, "err", err)
		return
	}
	e.broadcast(p)
	err := e.push(ctx, p)
	if ctx.Err() != nil {
		return // the hub is stopping: RequeuePushing takes it up again
	}
	now := e.now().UTC()
	p.UpdatedAt = now
	var limited *ratelimit.Error
	switch {
	case err == nil:
		p.State, p.Error, p.FinishedAt = PushPushed, "", &now
		e.logger.Info("image pushed to an external registry", "image", p.Image, "destination", p.Destination)
	case errors.As(err, &limited):
		p.State, p.Error, p.NextAt = PushQueued, textutil.EllipsizeBytes(err.Error(), 500), limited.Until
	default:
		p.Attempts++
		p.Error = textutil.EllipsizeBytes(err.Error(), 500)
		if p.Attempts >= maxPushAttempts {
			p.State, p.FinishedAt = PushFailed, &now
			e.logger.Warn("pushing an image to an external registry failed", "destination", p.Destination, "attempts", p.Attempts, "err", err)
		} else {
			p.State, p.NextAt = PushQueued, now.Add(min(time.Minute<<(p.Attempts-1), pushBackoffMax))
		}
	}
	if err := e.store.UpdatePush(ctx, p); err != nil {
		e.logger.Warn("record a push failed", "push", p.ID, "err", err)
	}
	e.broadcast(p)
}

// push sends the image from the hub's blob store to its destination.
func (e *Externals) push(ctx context.Context, p ImagePush) error {
	if e.blobs == nil {
		return errors.New("this hub has no blob store")
	}
	dst, err := oci.ParseReference(p.Destination)
	if err != nil {
		return err
	}
	root := oci.Descriptor{MediaType: p.MediaType, Digest: blob.Digest(p.Digest), Size: p.Size}
	_, err = e.client().Push(ctx, storeSource{blobs: e.blobs, keeper: e.keeper}, root, dst, oci.PushOptions{})
	e.note(ctx, NormalizeHost(dst.Registry), err)
	return err
}

func (e *Externals) broadcast(p ImagePush) {
	if e.updates != nil {
		e.updates.Broadcast(protocol.FleetKindRegistryPush, p)
	}
}

func newID() string { return uuid.Must(uuid.NewV7()).String() }
