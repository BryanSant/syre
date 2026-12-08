package controller

import (
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/registry"
)

// TestExternalRegistryREST (docs/design/registry.md, "External registries"): a person
// stores a registry's credential (sealed: never in an answer) and a push target of a
// project's image; bad input is refused.
func TestExternalRegistryREST(t *testing.T) {
	t.Parallel()
	cs := newChatServerLogging(t, &lockedBuffer{})
	cs.connectWorker(t, testWorkerInfo("w-dev", "dev"), nil, "w-dev")
	f := newPipelineFixture(t, cs.st, "w-dev")
	api := func(method, path string, body any, want int) []byte {
		t.Helper()
		code, raw := cs.api(t, method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}
	raw := api(http.MethodPut, "/api/registries/docker.io/credential", map[string]any{"username": "bryan", "token": "dckr_pat_secret"}, http.StatusOK)
	var reg registry.ExternalRegistry
	_ = json.Unmarshal(raw, &reg)
	if reg.Kind != registry.CredentialDockerHub || !reg.HasSecret || strings.Contains(string(raw), "dckr_pat") {
		t.Fatalf("credential %s", raw)
	}
	api(http.MethodPut, "/api/registries/docker.io/credential", map[string]any{"username": "bryan", "tokn": "x"}, http.StatusBadRequest)
	api(http.MethodPut, "/api/registries/quay.io/credential", map[string]any{"token": "x"}, http.StatusBadRequest)
	if raw := api(http.MethodGet, "/api/registries", nil, http.StatusOK); strings.Contains(string(raw), "dckr_pat") || !strings.Contains(string(raw), "docker.io") {
		t.Fatalf("list %s", raw)
	}
	var target registry.PushTarget
	_ = json.Unmarshal(api(http.MethodPost, "/api/projects/"+f.proj.SID+"/push-targets", map[string]any{"image": "api", "repository": "index.docker.io/bryan/api"},
		http.StatusCreated), &target)
	if target.Repository != "docker.io/bryan/api" || target.ProjectID != f.proj.ID {
		t.Fatalf("target %+v", target)
	}
	api(http.MethodPost, "/api/projects/"+f.proj.SID+"/push-targets", map[string]any{"image": "api", "repository": "docker.io/bryan/api"}, http.StatusBadRequest)
	api(http.MethodPost, "/api/projects/"+f.proj.SID+"/push-targets", map[string]any{"image": "api", "repository": "docker.io/bryan/api:v1"}, http.StatusBadRequest)
	api(http.MethodPost, "/api/projects/"+f.proj.SID+"/push-targets", map[string]any{"image": "a/b", "repository": "ghcr.io/x/y"}, http.StatusBadRequest)
	var listed struct {
		Targets []registry.PushTarget `json:"targets"`
		Pushes  []registry.ImagePush  `json:"pushes"`
	}
	_ = json.Unmarshal(api(http.MethodGet, "/api/projects/Factory/push-targets", nil, http.StatusOK), &listed)
	if len(listed.Targets) != 1 || listed.Pushes == nil {
		t.Fatalf("targets %+v", listed)
	}
	api(http.MethodDelete, "/api/push-targets/"+target.ID, nil, http.StatusOK)
	api(http.MethodDelete, "/api/push-targets/"+target.ID, nil, http.StatusNotFound)
	api(http.MethodDelete, "/api/registries/docker.io/credential", nil, http.StatusOK)
	api(http.MethodDelete, "/api/registries/docker.io/credential", nil, http.StatusNotFound)
}
