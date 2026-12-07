package gitutil

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProbeWorkspaceRootsDiscovery(t *testing.T) {
	home := t.TempDir()
	mk := func(parts ...string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(append([]string{home}, parts...)...), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mkFile := func(parts ...string) {
		t.Helper()
		p := filepath.Join(append([]string{home}, parts...)...)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("gitdir: /elsewhere\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Depth 1 and depth 2 repos under ~/src
	mk("src", "alpha", ".git")
	mk("src", "org", "beta", ".git")
	// Depth 3 under ~/src should NOT be counted (shallow depth 1-2)
	mk("src", "a", "b", "too-deep", ".git")
	// Skipped dirs under ~/src
	mk("src", "node_modules", "pkg", ".git")
	mk("src", ".hidden", "secret", ".git")
	mk("src", "AppData", "roaming", ".git")
	mk("src", "Library", "caches", ".git")
	// Linked git worktree (.git file, not dir) should NOT be counted
	mkFile("src", "wt-alpha", ".git")

	// Documents/GitHub with 1 repo
	mk("Documents", "GitHub", "my-tool", ".git")

	// Empty well-known dir
	mk("projects")

	// Ignored top-level OS dirs (not in well-known list)
	mk("AppData", "Local", "repo", ".git")
	mk("Library", "Developer", "repo", ".git")

	// Extra custom root inside home
	mk("my-code", "gamma", ".git")

	roots := ProbeWorkspaceRoots(context.Background(), home, []string{
		filepath.Join(home, "my-code"),
		filepath.Join(home, "src"), // duplicate of well-known
		home,                       // home itself must not be listed
		"/outside/path",            // outside home must not be listed
	})

	got := map[string]int{}
	for _, r := range roots {
		got[r.Path] = r.Repos
	}
	want := map[string]int{
		"src":              2,
		"Documents/GitHub": 1,
		"my-code":          1,
		"projects":         0,
	}
	if len(got) != len(want) {
		t.Fatalf("ProbeWorkspaceRoots = %+v, want %v", roots, want)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("root %q repos = %d, want %d (all=%+v)", k, got[k], w, roots)
		}
	}
	// First result should be highest repo count ("src").
	if roots[0].Path != "src" {
		t.Errorf("roots[0] = %+v, want src first", roots[0])
	}
}

func TestExtractRepoMetadataDiscovery(t *testing.T) {
	t.Run("README heading and summary beat manifest", func(t *testing.T) {
		dir := t.TempDir()
		readme := `---
title: frontmatter
---
<!-- comment -->
# [![Build](https://img.shields.io/badge/ci-ok-green)](https://ci.example) **Syre** [Orchestrator](https://syre.dev)

[![License](https://img.shields.io/badge/lic-MIT-blue)](LICENSE)

Syre is a **fleet orchestrator** for [coding agents](https://example.com) across your machines.

## Features
- Fast
`
		_ = os.WriteFile(filepath.Join(dir, "README.md"), []byte(readme), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"ignored-pkg","description":"ignored desc"}`), 0o644)

		meta := ExtractRepoMetadata(dir, "github.com/acme/syre-repo")
		if meta.SuggestedName != "Syre Orchestrator" {
			t.Errorf("SuggestedName = %q, want %q", meta.SuggestedName, "Syre Orchestrator")
		}
		wantSummary := "Syre is a fleet orchestrator for coding agents across your machines."
		if meta.Summary != wantSummary {
			t.Errorf("Summary = %q, want %q", meta.Summary, wantSummary)
		}
	})

	t.Run("package.json fallback", func(t *testing.T) {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"@acme/billing-ui","description":"Billing web portal"}`), 0o644)
		meta := ExtractRepoMetadata(dir, "github.com/acme/repo-x")
		if meta.SuggestedName != "billing-ui" {
			t.Errorf("SuggestedName = %q, want billing-ui", meta.SuggestedName)
		}
		if meta.Summary != "Billing web portal" {
			t.Errorf("Summary = %q, want Billing web portal", meta.Summary)
		}
	})

	t.Run("Cargo.toml fallback", func(t *testing.T) {
		dir := t.TempDir()
		cargo := "[package]\nname = \"fast-indexer\"\nversion = \"0.1.0\"\ndescription = \"Blazing fast code indexer\"\n"
		_ = os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte(cargo), 0o644)
		meta := ExtractRepoMetadata(dir, "")
		if meta.SuggestedName != "fast-indexer" {
			t.Errorf("SuggestedName = %q, want fast-indexer", meta.SuggestedName)
		}
		if meta.Summary != "Blazing fast code indexer" {
			t.Errorf("Summary = %q, want Blazing fast code indexer", meta.Summary)
		}
	})

	t.Run("go.mod fallback strips major version", func(t *testing.T) {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module github.com/acme/scheduler/v2\n\ngo 1.24\n"), 0o644)
		meta := ExtractRepoMetadata(dir, "")
		if meta.SuggestedName != "scheduler" {
			t.Errorf("SuggestedName = %q, want scheduler", meta.SuggestedName)
		}
	})

	t.Run("pyproject.toml fallback", func(t *testing.T) {
		dir := t.TempDir()
		py := "[project]\nname = \"ml-pipeline\"\ndescription = \"Training and evaluation pipeline\"\n"
		_ = os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte(py), 0o644)
		meta := ExtractRepoMetadata(dir, "")
		if meta.SuggestedName != "ml-pipeline" {
			t.Errorf("SuggestedName = %q, want ml-pipeline", meta.SuggestedName)
		}
		if meta.Summary != "Training and evaluation pipeline" {
			t.Errorf("Summary = %q, want Training and evaluation pipeline", meta.Summary)
		}
	})

	t.Run("remote URL fallback", func(t *testing.T) {
		dir := t.TempDir()
		meta := ExtractRepoMetadata(dir, "github.com/acme/payment-gateway")
		if meta.SuggestedName != "payment-gateway" {
			t.Errorf("SuggestedName = %q, want payment-gateway", meta.SuggestedName)
		}
	})

	t.Run("directory basename title-case fallback", func(t *testing.T) {
		parent := t.TempDir()
		dir := filepath.Join(parent, "my-cool_tool")
		_ = os.MkdirAll(dir, 0o755)
		meta := ExtractRepoMetadata(dir, "")
		if meta.SuggestedName != "My Cool Tool" {
			t.Errorf("SuggestedName = %q, want My Cool Tool", meta.SuggestedName)
		}
	})

	t.Run("DiscoverCheckouts populates SuggestedName and Summary", func(t *testing.T) {
		root := t.TempDir()
		repoDir := filepath.Join(root, "acme-api")
		initTempGitRepoWithRemote(t, repoDir, "https://github.com/acme/acme-api.git")
		_ = os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Acme API\n\nCore HTTP API service for Acme.\n"), 0o644)

		found := DiscoverCheckouts(context.Background(), []string{root}, 2)
		if len(found) != 1 {
			t.Fatalf("expected 1 checkout, got %d", len(found))
		}
		if found[0].SuggestedName != "Acme API" {
			t.Errorf("SuggestedName = %q, want Acme API", found[0].SuggestedName)
		}
		if !strings.Contains(found[0].Summary, "Core HTTP API service") {
			t.Errorf("Summary = %q, want Core HTTP API service...", found[0].Summary)
		}
	})
}
