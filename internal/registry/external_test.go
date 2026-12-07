package registry_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/oci/ocitest"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/registry"
)

// fakeSealer seals by reversing and prefixing, bound to the host (a value sealed for one
// host does not open for another).
type fakeSealer struct{}

func reverse(s string) string {
	r := []rune(s)
	for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
		r[i], r[j] = r[j], r[i]
	}
	return string(r)
}

func (fakeSealer) Seal(host, plain string) (string, error) {
	return "sealed:" + host + ":" + reverse(plain), nil
}
func (fakeSealer) Open(host, sealed string) (string, error) {
	rest, ok := strings.CutPrefix(sealed, "sealed:"+host+":")
	if !ok {
		return "", errors.New("sealed for another host")
	}
	return reverse(rest), nil
}

type fakeForgeTokens map[string]string

func (f fakeForgeTokens) Token(_ context.Context, host string) (string, error) {
	if t, ok := f[host]; ok {
		return t, nil
	}
	return "", errors.New("no token")
}

func (w *world) externals(d registry.ExternalDeps) *registry.Externals {
	d.Store, d.Sealer, d.Blobs, d.Keeper, d.Now = w.st, fakeSealer{}, w.disk, w.blobs, w.clock.now
	return registry.NewExternals(d)
}

// A registry's credential is stored sealed and shown without its secrets; each kind
// says what it needs.
func TestExternalCredentials(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	ext := w.externals(registry.ExternalDeps{Tokens: fakeForgeTokens{"github.com": "ghp_forge"}})

	if _, err := ext.SetCredential(ctx, "docker.io", registry.CredentialInput{Username: "bryan"}); !errors.Is(err, registry.ErrInvalid) {
		t.Fatalf("docker hub without a token: %v", err)
	}
	if _, err := ext.SetCredential(ctx, "registry.example", registry.CredentialInput{Token: "x"}); !errors.Is(err, registry.ErrInvalid) {
		t.Fatalf("a host of no known kind: %v", err)
	}
	if _, err := ext.SetCredential(ctx, "123456789012.dkr.ecr.eu-west-1.amazonaws.com", registry.CredentialInput{AccessKeyID: "AKID"}); !errors.Is(err, registry.ErrInvalid) {
		t.Fatalf("ecr without a secret key: %v", err)
	}
	if _, err := ext.SetCredential(ctx, "europe-docker.pkg.dev", registry.CredentialInput{ServiceAccountJSON: `{"type":"user"}`}); !errors.Is(err, registry.ErrInvalid) {
		t.Fatalf("gar with a key that is no service account: %v", err)
	}
	hub, err := ext.SetCredential(ctx, "https://index.docker.io/", registry.CredentialInput{Username: "bryan", Token: "dckr_pat_secret"})
	if err != nil || hub.Host != "docker.io" || hub.Kind != registry.CredentialDockerHub || !hub.HasSecret {
		t.Fatalf("docker hub %+v %v", hub, err)
	}
	// A change of user name alone keeps the token.
	if _, err := ext.SetCredential(ctx, "docker.io", registry.CredentialInput{Username: "sant"}); err != nil {
		t.Fatal(err)
	}
	cred, ok, err := ext.Credential(ctx, "docker.io")
	if err != nil || !ok || cred.Username != "sant" || cred.Password != "dckr_pat_secret" {
		t.Fatalf("docker hub credential %v %v %v", cred, ok, err)
	}
	rec, err := w.st.GetExternal(ctx, "docker.io")
	if err != nil || strings.Contains(rec.Sealed, "dckr_pat_secret") || !strings.HasPrefix(rec.Sealed, "sealed:docker.io:") {
		t.Fatalf("stored %+v %v", rec, err)
	}
	list, err := ext.Registries(ctx)
	raw, _ := json.Marshal(list)
	if err != nil || len(list) != 1 || strings.Contains(string(raw), "dckr_pat") || strings.Contains(string(raw), "sealed") {
		t.Fatalf("list %s %v", raw, err)
	}

	// GHCR with no credential of its own uses the forge token store's GitHub token.
	cred, ok, err = ext.Credential(ctx, "ghcr.io")
	if err != nil || !ok || cred.Password != "ghp_forge" {
		t.Fatalf("ghcr from the forge store %v %v %v", cred, ok, err)
	}
	if _, err := ext.SetCredential(ctx, "ghcr.io", registry.CredentialInput{Token: "ghp_packages"}); err != nil {
		t.Fatal(err)
	}
	if cred, _, _ = ext.Credential(ctx, "ghcr.io"); cred.Password != "ghp_packages" {
		t.Fatalf("ghcr's own token %v", cred)
	}
	// A registry with no credential is anonymous.
	if _, ok, err := ext.Credential(ctx, "quay.io"); ok || err != nil {
		t.Fatalf("quay %v %v", ok, err)
	}
	if err := ext.DeleteCredential(ctx, "docker.io"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := ext.Credential(ctx, "docker.io"); ok {
		t.Fatal("a deleted credential is still used")
	}
}

// ECR's password is minted with GetAuthorizationToken, signed with Signature Version 4,
// and kept until shortly before it expires; the key may come from the hub's environment.
func TestECRCredentialIsMinted(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	var calls atomic.Int32
	var lastKey atomic.Value
	ecr := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		date := w.clock.now().UTC().Format("20060102")
		if r.Method != http.MethodPost || r.Header.Get("X-Amz-Target") != "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken" ||
			r.Header.Get("Content-Type") != "application/x-amz-json-1.1" || string(body) != "{}" ||
			!strings.Contains(auth, "/"+date+"/eu-west-1/ecr/aws4_request, SignedHeaders=content-type;host;x-amz-date") {
			http.Error(rw, "bad request: "+auth, http.StatusBadRequest)
			return
		}
		calls.Add(1)
		key, _, _ := strings.Cut(strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 Credential="), "/")
		lastKey.Store(key)
		fmt.Fprintf(rw, `{"authorizationData":[{"authorizationToken":"%s","expiresAt":%d,"proxyEndpoint":"https://x"}]}`,
			base64.StdEncoding.EncodeToString([]byte("AWS:ecr-password")), w.clock.now().Add(12*time.Hour).Unix())
	}))
	defer ecr.Close()
	env := map[string]string{"AWS_ACCESS_KEY_ID": "AKIDENV", "AWS_SECRET_ACCESS_KEY": "envsecret"}
	ext := w.externals(registry.ExternalDeps{ECREndpoint: func(region string) string { return ecr.URL + "/" + region },
		Getenv: func(k string) string { return env[k] }})
	const host = "123456789012.dkr.ecr.eu-west-1.amazonaws.com"
	r, err := ext.SetCredential(ctx, host, registry.CredentialInput{AccessKeyID: "AKIDSTORED", SecretAccessKey: "storedsecret"})
	if err != nil || r.Kind != registry.CredentialECR || r.Region != "eu-west-1" || r.AccessKeyID != "AKIDSTORED" {
		t.Fatalf("ecr %+v %v", r, err)
	}
	for range 3 {
		cred, ok, err := ext.Credential(ctx, host)
		if err != nil || !ok || cred.Username != "AWS" || cred.Password != "ecr-password" {
			t.Fatalf("ecr credential %v %v %v", cred, ok, err)
		}
	}
	if calls.Load() != 1 || lastKey.Load() != "AKIDSTORED" {
		t.Fatalf("%d mints with %v", calls.Load(), lastKey.Load())
	}
	// Close to its expiry it is minted again.
	w.clock.advance(12*time.Hour - time.Minute)
	if _, _, err := ext.Credential(ctx, host); err != nil || calls.Load() != 2 {
		t.Fatalf("re-mint: %d %v", calls.Load(), err)
	}
	// From the hub's environment.
	if _, err := ext.SetCredential(ctx, host, registry.CredentialInput{FromEnvironment: true}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ext.Credential(ctx, host); err != nil || lastKey.Load() != "AKIDENV" {
		t.Fatalf("from the environment: %v %v", lastKey.Load(), err)
	}
	// A refused key is reported, its secret nowhere in the error.
	env["AWS_SECRET_ACCESS_KEY"] = ""
	if _, err := ext.SetCredential(ctx, host, registry.CredentialInput{FromEnvironment: true}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ext.Credential(ctx, host); err == nil || !strings.Contains(err.Error(), "AWS_SECRET_ACCESS_KEY") {
		t.Fatalf("no key in the environment: %v", err)
	}
	if got, _ := ext.Registry(ctx, host); got.LastError == "" {
		t.Fatalf("the failure is not recorded: %+v", got)
	}
}

// GAR's password is an OAuth access token minted from a service account key with the
// JWT bearer grant, signed RS256 with the key.
func TestGARCredentialIsMinted(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	var calls atomic.Int32
	var tokenURI string
	google := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil || r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
			http.Error(rw, "bad grant", http.StatusBadRequest)
			return
		}
		parts := strings.Split(r.Form.Get("assertion"), ".")
		if len(parts) != 3 {
			http.Error(rw, "bad jwt", http.StatusBadRequest)
			return
		}
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sig) != nil {
			http.Error(rw, "bad signature", http.StatusUnauthorized)
			return
		}
		var claims struct {
			Iss   string `json:"iss"`
			Scope string `json:"scope"`
			Aud   string `json:"aud"`
			Iat   int64  `json:"iat"`
			Exp   int64  `json:"exp"`
		}
		hdr, _ := base64.RawURLEncoding.DecodeString(parts[0])
		raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
		if json.Unmarshal(raw, &claims) != nil || claims.Iss != "deployer@proj.iam.gserviceaccount.com" || claims.Aud != tokenURI ||
			claims.Scope != "https://www.googleapis.com/auth/cloud-platform" || claims.Exp-claims.Iat != 3600 ||
			!strings.Contains(string(hdr), `"kid":"key-1"`) || !strings.Contains(string(hdr), `"alg":"RS256"`) {
			http.Error(rw, "bad claims "+string(raw), http.StatusBadRequest)
			return
		}
		calls.Add(1)
		_, _ = io.WriteString(rw, `{"access_token":"ya29.access","expires_in":3599,"token_type":"Bearer"}`)
	}))
	defer google.Close()
	tokenURI = google.URL + "/token"
	sa, _ := json.Marshal(map[string]string{"type": "service_account", "client_email": "deployer@proj.iam.gserviceaccount.com",
		"private_key_id": "key-1", "private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), "token_uri": tokenURI})
	keyFile := t.TempDir() + "/sa.json"
	if err := os.WriteFile(keyFile, sa, 0o600); err != nil {
		t.Fatal(err)
	}
	ext := w.externals(registry.ExternalDeps{Getenv: func(k string) string {
		if k == "GOOGLE_APPLICATION_CREDENTIALS" {
			return keyFile
		}
		return ""
	}})
	r, err := ext.SetCredential(ctx, "europe-docker.pkg.dev", registry.CredentialInput{ServiceAccountJSON: string(sa)})
	if err != nil || r.Kind != registry.CredentialGAR || r.ClientEmail != "deployer@proj.iam.gserviceaccount.com" {
		t.Fatalf("gar %+v %v", r, err)
	}
	cred, ok, err := ext.Credential(ctx, "europe-docker.pkg.dev")
	if err != nil || !ok || cred.Username != "oauth2accesstoken" || cred.Password != "ya29.access" {
		t.Fatalf("gar credential %v %v %v", cred, ok, err)
	}
	if _, err := ext.SetCredential(ctx, "europe-docker.pkg.dev", registry.CredentialInput{FromEnvironment: true}); err != nil {
		t.Fatal(err)
	}
	if cred, _, err := ext.Credential(ctx, "europe-docker.pkg.dev"); err != nil || cred.Password != "ya29.access" || calls.Load() != 2 {
		t.Fatalf("gar from the environment %v %d %v", cred, calls.Load(), err)
	}
}

// After a passed run on the default branch, the hub pushes the image from its blob store
// to every external repository the project names, tagged with the commit, signing in
// through the registry's token service. A redelivered event pushes nothing twice; a
// refused credential is retried later and then given up.
func TestPushToAnExternalRegistry(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	ext := w.externals(registry.ExternalDeps{})
	reg := ocitest.New(t, ocitest.Options{Username: "bryan", Password: "dckr_pat", TokenLife: 2 * time.Minute})
	src := newLayout(t)
	root := image(t, src, "amd64", random(t, 3000), random(t, 70<<10))
	for _, d := range digests(t, src, root) {
		b, err := os.ReadFile(src.BlobPath(oci.Digest(d)))
		if err != nil {
			t.Fatal(err)
		}
		w.stored(b)
	}
	if _, err := ext.SetCredential(ctx, reg.Host(), registry.CredentialInput{Kind: registry.CredentialDockerHub, Username: "bryan", Token: "dckr_pat"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ext.AddPushTarget(ctx, "proj-1", "web", reg.Host()+"/acme/web:v1", "laptop"); !errors.Is(err, registry.ErrInvalid) {
		t.Fatalf("a target with a tag: %v", err)
	}
	target, err := ext.AddPushTarget(ctx, "proj-1", "web", reg.Host()+"/acme/web", "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ext.AddPushTarget(ctx, "proj-1", "web", reg.Host()+"/acme/web", "laptop"); !errors.Is(err, registry.ErrInvalid) {
		t.Fatalf("the same target twice: %v", err)
	}
	const sha = "0123456789abcdef0123456789abcdef01234567"
	ev := pipeline.RunFinished{RunID: "run-1", RunSID: "pl12345", ProjectID: "proj-1", SHA: sha, DefaultBranch: true,
		State: protocol.PipelinePassed, Images: []pipeline.ImageFile{
			{Name: "web", Digest: string(root.Digest), MediaType: root.MediaType, ManifestSize: root.Size},
			{Name: "worker", Digest: string(root.Digest), MediaType: root.MediaType, ManifestSize: root.Size}}}
	// A run on another branch publishes nothing.
	other := ev
	other.DefaultBranch = false
	for _, e := range []pipeline.RunFinished{other, ev, ev} {
		if err := ext.OnRunFinished(ctx, events.Meta{}, e); err != nil {
			t.Fatal(err)
		}
	}
	pushes, _ := ext.Pushes(ctx, registry.ImagePushFilter{ProjectID: "proj-1"})
	if len(pushes) != 1 || pushes[0].State != registry.PushQueued || pushes[0].Destination != reg.Host()+"/acme/web:"+sha {
		t.Fatalf("pushes %+v", pushes)
	}
	ext.PushDue(ctx)
	got, ok := reg.Has("acme/web", sha)
	if !ok || got != string(root.Digest) {
		t.Fatalf("pushed %q %v", got, ok)
	}
	pushes, _ = ext.Pushes(ctx, registry.ImagePushFilter{TargetID: target.ID})
	if pushes[0].State != registry.PushPushed || pushes[0].FinishedAt == nil {
		t.Fatalf("push %+v", pushes[0])
	}
	// The same image again (another run) sends no blob twice.
	tokensBefore := reg.Issued
	ev.RunID = "run-2"
	if err := ext.OnRunFinished(ctx, events.Meta{}, ev); err != nil {
		t.Fatal(err)
	}
	ext.PushDue(ctx)
	if pushes, _ = ext.Pushes(ctx, registry.ImagePushFilter{}); len(pushes) != 2 || pushes[0].State != registry.PushPushed || reg.Issued < tokensBefore {
		t.Fatalf("second push %+v", pushes)
	}

	// A refused credential: tried again a minute later, attempts counted, then given up.
	if _, err := ext.SetCredential(ctx, reg.Host(), registry.CredentialInput{Kind: registry.CredentialDockerHub, Username: "bryan", Token: "wrong"}); err != nil {
		t.Fatal(err)
	}
	ev.RunID = "run-3"
	if err := ext.OnRunFinished(ctx, events.Meta{}, ev); err != nil {
		t.Fatal(err)
	}
	for i := range 8 {
		ext.PushDue(ctx)
		pushes, _ = ext.Pushes(ctx, registry.ImagePushFilter{Limit: 1})
		p := pushes[0]
		if p.Attempts != i+1 || !strings.Contains(p.Error, "refused") {
			t.Fatalf("attempt %d: %+v", i, p)
		}
		if i < 7 && (p.State != registry.PushQueued || !p.NextAt.After(w.clock.now())) {
			t.Fatalf("attempt %d: %+v", i, p)
		}
		w.clock.advance(2 * time.Hour)
	}
	if pushes[0].State != registry.PushFailed {
		t.Fatalf("given up: %+v", pushes[0])
	}
	if _, err := ext.RetryPush(ctx, pushes[0]); err != nil {
		t.Fatal(err)
	}
	if err := ext.DeletePushTarget(ctx, target.ID); err != nil {
		t.Fatal(err)
	}
	if pushes, _ = ext.Pushes(ctx, registry.ImagePushFilter{}); len(pushes) != 0 {
		t.Fatalf("a deleted target's pushes %+v", pushes)
	}
}

// A deploy target gets a pull token for the one repository its image is in, minted with
// the hub's credential; the hub's own token never leaves it.
func TestPullCredentialForADeployTarget(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	ext := w.externals(registry.ExternalDeps{})
	reg := ocitest.New(t, ocitest.Options{Username: "bryan", Password: "ghp_secret", TokenLife: 10 * time.Minute})
	d := reg.PutManifest("acme/db", "16", oci.MediaTypeImageIndex, []byte(`{"schemaVersion":2,"mediaType":"`+oci.MediaTypeImageIndex+`","manifests":[]}`))
	if _, err := ext.SetCredential(ctx, reg.Host(), registry.CredentialInput{Kind: registry.CredentialGHCR, Username: "bryan", Token: "ghp_secret"}); err != nil {
		t.Fatal(err)
	}
	cred, expires, ok, err := ext.PullCredential(ctx, reg.Host()+"/acme/db@"+d)
	if err != nil || !ok || cred.Token == "" || cred.Password != "" || cred.Token == "ghp_secret" {
		t.Fatalf("pull credential %v %v %v", cred, ok, err)
	}
	if until := time.Until(expires); until < 9*time.Minute {
		t.Fatalf("expires in %s", until)
	}
	if scope := reg.Scopes[len(reg.Scopes)-1]; scope != "repository:acme/db:pull" {
		t.Fatalf("scope %q", scope)
	}
	if _, _, _, err := ext.PullCredential(ctx, "not a reference"); !errors.Is(err, registry.ErrInvalid) {
		t.Fatalf("bad reference: %v", err)
	}
}
