package gitops

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	d1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	d2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

const deployment = `# The api's deployment.
apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    spec:
      containers:
        - name: sidecar
          image: "envoyproxy/envoy:v1.30"   # pinned by hand
        - name: api
          image: ghcr.io/acme/api:latest # replaced by Syre
          ports:
            - containerPort: 8080
---
apiVersion: v1
kind: Service
metadata:
  name: api
`

// The yaml rule changes only the scalar's characters: comments, quoting, other
// documents and the rest of the file stay byte for byte.
func TestSetYAMLInPlace(t *testing.T) {
	out, err := SetYAML([]byte(deployment), "spec.template.spec.containers[name=api].image", "ghcr.io/acme/api@"+d1)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(deployment, "ghcr.io/acme/api:latest # replaced", "ghcr.io/acme/api@"+d1+" # replaced", 1)
	if string(out) != want {
		t.Fatalf("got\n%s\nwant\n%s", out, want)
	}
	// A quoted scalar keeps its quotes; an index selects.
	out, err = SetYAML(out, "spec.template.spec.containers[0].image", "envoyproxy/envoy@"+d2)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `image: "envoyproxy/envoy@`+d2+`"   # pinned by hand`) {
		t.Fatalf("quoted scalar:\n%s", out)
	}
	// The same value again changes nothing.
	again, err := SetYAML(out, "spec.template.spec.containers[name=api].image", "ghcr.io/acme/api@"+d1)
	if err != nil || string(again) != string(out) {
		t.Fatalf("a second set changed the file: %v", err)
	}
}

func TestSetYAMLRefusals(t *testing.T) {
	for _, tc := range []struct{ name, doc, key string }{
		{"missing path", deployment, "spec.template.spec.containers[name=web].image"},
		{"not a scalar", deployment, "spec.template.spec.containers"},
		{"bad key", deployment, "spec..image"},
		{"bad bracket", deployment, "spec.containers[name].image"},
		{"block scalar", "image: |\n  ghcr.io/acme/api\n", "image"},
		{"not yaml", "a: [b\n", "a"},
	} {
		if _, err := SetYAML([]byte(tc.doc), tc.key, "ghcr.io/acme/api@"+d1); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", tc.name, err)
		}
	}
	if err := CheckKey("spec.template.spec.containers[name=api].image"); err != nil {
		t.Fatal(err)
	}
}

// The kustomize rule sets (or adds) the images: entry, drops newTag, and leaves a file
// that already pins the digest untouched.
func TestSetKustomizeImage(t *testing.T) {
	const k = `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - deployment.yaml
images:
  - name: api
    newTag: v1
`
	out, err := SetKustomizeImage([]byte(k), "api", "ghcr.io/acme/api", d1)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"- name: api", "newName: ghcr.io/acme/api", "digest: " + d1, "- deployment.yaml"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(string(out), "newTag") {
		t.Fatalf("newTag kept:\n%s", out)
	}
	same, err := SetKustomizeImage(out, "api", "ghcr.io/acme/api", d1)
	if err != nil || string(same) != string(out) {
		t.Fatalf("a second set changed the file: %v\n%s", err, same)
	}
	// A new entry; a name that is the repository takes no newName.
	out, err = SetKustomizeImage(out, "ghcr.io/acme/web", "ghcr.io/acme/web", d2)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "- name: ghcr.io/acme/web\n    digest: "+d2) {
		t.Fatalf("new entry:\n%s", out)
	}
	// No images: list yet.
	out, err = SetKustomizeImage([]byte("resources:\n  - a.yaml\n"), "api", "", d1)
	if err != nil || !strings.Contains(string(out), "images:\n  - name: api\n    digest: "+d1) {
		t.Fatalf("added list: %v\n%s", err, out)
	}
	if _, err := SetKustomizeImage([]byte("- a\n"), "api", "", d1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a list as a kustomization: %v", err)
	}
}

// Apply makes the edits in a directory and lists the files it changed.
func TestApply(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "prod"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "prod", "deployment.yaml"), []byte(deployment), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "prod", DefaultKustomization), []byte("resources:\n  - deployment.yaml\n"), 0o644)
	edits := []Edit{
		{Kind: KindYAML, File: "prod/deployment.yaml", Key: "spec.template.spec.containers[name=api].image", Repository: "ghcr.io/acme/api", Digest: d1},
		{Kind: KindKustomize, File: "prod/kustomization.yaml", Name: "api", Repository: "ghcr.io/acme/api", Digest: d1},
	}
	changed, err := Apply(dir, edits)
	if err != nil || len(changed) != 2 {
		t.Fatalf("Apply = %v %v", changed, err)
	}
	if changed, err := Apply(dir, edits); err != nil || len(changed) != 0 {
		t.Fatalf("second Apply = %v %v", changed, err)
	}
	for _, bad := range []Edit{
		{Kind: KindYAML, File: "../escape.yaml", Key: "a"},
		{Kind: KindYAML, File: "prod/missing.yaml", Key: "a"},
		{Kind: "helm", File: "prod/deployment.yaml"},
	} {
		if _, err := Apply(dir, []Edit{bad}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: %v, want ErrInvalid", bad, err)
		}
	}
}
