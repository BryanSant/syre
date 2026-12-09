package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/registry"
	"github.com/BryanSant/syre/internal/store"
)

// The OCI registry on the hub's listener with authentication on: the credentials git
// takes sign in as HTTP Basic passwords (a machine and a person push, an MCP credential
// only pulls, nothing else gets in); a project's repositories show in its REST view and
// a tag is deleted there; Settings → Storage carries the registry's size and the blob
// collector's last run; deleting the project forgets its repositories.
func TestRegistryOverTheHub(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, ts, _ := newMachineAuthServerWith(t, func(c *config.ControllerConfig) {
		c.Blobs.Dir = filepath.Join(t.TempDir(), "blobs")
	})
	admin := map[string]string{"Authorization": "Bearer " + machineAdminTok, "Content-Type": "application/json"}
	call := func(method, path, body string, headers map[string]string, want int) []byte {
		t.Helper()
		resp := doReq(t, method, ts.URL+path, strings.NewReader(body), headers)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, raw)
		}
		return raw
	}
	var proj store.Project
	if err := json.Unmarshal(call(http.MethodPost, "/api/projects", `{"name":"Factory"}`, admin, http.StatusCreated), &proj); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	device := func(name, kind string) string {
		secret, hash, err := auth.NewDeviceSecret()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := srv.store.CreateDevice(ctx, store.Device{Name: name, Kind: kind, SecretHash: hash, CreatedAt: now, LastUsedAt: now,
			ExpiresAt: now.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		return secret
	}
	person, mcp := device("laptop", store.DeviceKindCLI), device("orchestrator", store.DeviceKindMCP)
	machine := testMachineCredential(t, srv, wA)

	u, _ := url.Parse(ts.URL)
	client := func(token string) *oci.Client {
		return &oci.Client{Credentials: oci.Credentials{u.Host: {Username: "syre", Password: token}}}
	}
	ref := func(s string) oci.Reference {
		r, err := oci.ParseReference(u.Host + "/" + s)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// An image in a layout, as a build would leave it.
	src, err := oci.CreateLayout(filepath.Join(t.TempDir(), "layout"))
	if err != nil {
		t.Fatal(err)
	}
	put := func(mt string, b []byte) oci.Descriptor {
		d := oci.Descriptor{MediaType: mt, Digest: blob.DigestOf(b), Size: int64(len(b))}
		if err := src.Write(ctx, d, bytes.NewReader(b)); err != nil {
			t.Fatal(err)
		}
		return d
	}
	cfg := put(oci.MediaTypeImageConfig, []byte(`{"architecture":"amd64","os":"linux"}`))
	layer := put(oci.MediaTypeImageLayerGz, bytes.Repeat([]byte("layer "), 5000))
	body, _ := json.Marshal(oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageManifest, Config: cfg, Layers: []oci.Descriptor{layer}})
	m := put(oci.MediaTypeImageManifest, body)

	// No credential: 401 with a Basic challenge; a browser session never signs in.
	resp := doReq(t, http.MethodGet, ts.URL+"/v2/", nil, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Basic") {
		t.Fatalf("anonymous /v2/: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v2/", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: person})
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a cookie: %v %v", resp, err)
	}

	// A machine pushes; a person and the recovery key pull; the MCP credential pulls
	// but cannot push.
	if _, err := client(machine).Push(ctx, src, m, ref("factory/api:v1"), oci.PushOptions{}); err != nil {
		t.Fatal(err)
	}
	for name, tok := range map[string]string{"person": person, "recovery key": machineAdminTok, "mcp": mcp} {
		dst, _ := oci.CreateLayout(filepath.Join(t.TempDir(), "pull"))
		if got, err := client(tok).Pull(ctx, ref("factory/api:v1"), dst, oci.PullOptions{}); err != nil || got.Digest != m.Digest {
			t.Fatalf("%s pull: %v %v", name, got, err)
		}
	}
	var refused *oci.Error
	if _, err := client(mcp).Push(ctx, src, m, ref("factory/api:mcp"), oci.PushOptions{}); !errors.As(err, &refused) || refused.Status != http.StatusForbidden ||
		!refused.HasCode("DENIED") {
		t.Fatalf("an MCP push: %v", err)
	}
	if _, err := client("smc_nope").Resolve(ctx, ref("factory/api:v1")); !errors.Is(err, oci.ErrUnauthorized) {
		t.Fatalf("a wrong credential: %v", err)
	}
	// The project's sid names it too.
	if _, err := client(person).Resolve(ctx, ref(proj.SID+"/api:v1")); err != nil {
		t.Fatalf("by sid: %v", err)
	}

	// The web app's view of it; a tag deleted there.
	var view registry.ProjectView
	if err := json.Unmarshal(call(http.MethodGet, "/api/projects/"+proj.SID+"/registry", "", admin, http.StatusOK), &view); err != nil {
		t.Fatal(err)
	}
	if view.Key != "factory" || len(view.Repositories) != 1 || view.Repositories[0].Name != "factory/api" || len(view.Repositories[0].Tags) != 1 ||
		view.Repositories[0].Tags[0].Size != m.Size+cfg.Size+layer.Size || string(view.Repositories[0].Tags[0].Digest) != string(m.Digest) {
		t.Fatalf("view %+v", view)
	}
	call(http.MethodGet, "/api/projects/"+proj.SID+"/registry", "", map[string]string{"Authorization": "Bearer " + mcp}, http.StatusForbidden)
	repo := view.Repositories[0]
	call(http.MethodDelete, fmt.Sprintf("/api/registry/repositories/%s/tags/v1", repo.ID), "", admin, http.StatusOK)
	if tags, err := client(person).Tags(ctx, ref("factory/api")); err != nil || len(tags) != 0 {
		t.Fatalf("tags after deleting v1: %v %v", tags, err)
	}

	// A compaction pass runs the registry's step and the collector; Storage shows both.
	if _, err := srv.hub.runCompaction(ctx, "manual", true); err != nil {
		t.Fatal(err)
	}
	var st StorageResponse
	if err := json.Unmarshal(call(http.MethodGet, "/api/storage?fresh=1", "", admin, http.StatusOK), &st); err != nil {
		t.Fatal(err)
	}
	if st.Registry == nil || st.Registry.Repositories != 1 || st.Registry.Manifests != 1 || st.Registry.Bytes == 0 || st.BlobGC == nil {
		t.Fatalf("storage: registry %+v gc %+v", st.Registry, st.BlobGC)
	}
	steps := []string{}
	for _, s := range srv.hub.CompactionState().Steps {
		steps = append(steps, s.Step)
	}
	if !strings.Contains(strings.Join(steps, ","), "registry,blobs") {
		t.Fatalf("compaction steps %v", steps)
	}

	// Deleting the project forgets its repositories.
	call(http.MethodDelete, "/api/projects/"+proj.SID, "", admin, http.StatusOK)
	if err := srv.hub.mods.bus.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	counts, err := srv.hub.mods.registry.Stats(ctx)
	if err != nil || counts.Repositories != 0 {
		t.Fatalf("after the project went: %+v %v", counts, err)
	}
}
