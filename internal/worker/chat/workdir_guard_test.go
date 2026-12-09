package chat

import (
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/BryanSant/syre/internal/pathutil"
	"github.com/BryanSant/syre/internal/protocol"
)

func TestWorkdirAutoApproveInWorkdirVsEscalateOutside(t *testing.T) {
	workdir := t.TempDir()
	demoDir := filepath.Join(workdir, "demo")
	if err := os.MkdirAll(demoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()

	open := protocol.AgentChatOpen{
		Cwd:                workdir,
		AutoApproveWorkdir: true,
		EngineCheckouts:    []protocol.TaskCheckout{{RepoName: "demo", Path: demoDir}},
	}
	approves := func(o protocol.AgentChatOpen, tc *protocol.AgentToolCall, raw string) bool {
		var rv jsontext.Value
		if raw != "" {
			rv = jsontext.Value(raw)
		}
		_, ok := workdirAutoApproves(&o, protocol.ApprovalModeAuto, tc, rv)
		return ok
	}

	allowed := []struct {
		name string
		tc   *protocol.AgentToolCall
		raw  string
	}{
		{
			name: "ls_in_workdir",
			tc:   &protocol.AgentToolCall{Name: "run_command", Kind: "execute", Title: "ls -la"},
			raw:  `{"rawInput":{"CommandLine":"cd '` + filepath.ToSlash(demoDir) + `' && ls -la && git status -sb","WaitMsBeforeAsync":5000}}`,
		},
		{
			name: "go_test_relative",
			tc:   &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"go test ./..."}`},
		},
		{
			name: "rm_rf_relative_build_dir",
			tc:   &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"rm -rf build/"}`},
		},
		{
			name: "edit_in_workdir",
			tc:   &protocol.AgentToolCall{Name: "Edit", Kind: "edit", Input: `{"file_path":"` + filepath.ToSlash(filepath.Join(demoDir, "main.go")) + `"}`},
		},
		{
			name: "read_relative",
			tc:   &protocol.AgentToolCall{Name: "Read", Kind: "read", Input: `{"path":"demo/README.md"}`},
		},
		{
			name: "git_push_force_feature_branch",
			tc:   &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"git push --force-with-lease origin syre/SYR-12345"}`},
		},
	}
	for _, tc := range allowed {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			if !approves(open, tc.tc, tc.raw) {
				t.Fatal("expected auto-allow")
			}
		})
	}

	escalated := []struct {
		name string
		tc   *protocol.AgentToolCall
		raw  string
	}{
		{
			name: "edit_outside_workdir",
			tc:   &protocol.AgentToolCall{Name: "Edit", Kind: "edit", Input: `{"file_path":"` + filepath.ToSlash(filepath.Join(outsideDir, "secret.txt")) + `"}`},
		},
		{
			name: "read_parent_traversal",
			tc:   &protocol.AgentToolCall{Name: "Read", Kind: "read", Input: `{"path":"../../etc/passwd"}`},
		},
		{
			name: "rm_rf_outside_workdir",
			tc:   &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"rm -rf ` + filepath.ToSlash(outsideDir) + `"}`},
		},
		{
			name: "rm_rf_workdir_root",
			tc:   &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"rm -rf ."}`},
		},
		{
			name: "sudo_command",
			tc:   &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"sudo ls -la"}`},
		},
		{
			name: "sudo_chained",
			tc:   &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"ls && sudo rm -rf build"}`},
		},
		{
			name: "git_push_force_main",
			tc:   &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"git push --force origin main"}`},
		},
		{
			name: "git_push_f_master",
			tc:   &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"git push -f origin master"}`},
		},
		{
			name: "git_push_force_no_branch",
			tc:   &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"git push --force"}`},
		},
		{
			name: "cd_outside_workdir",
			tc:   &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"cd ` + filepath.ToSlash(outsideDir) + ` && ls"}`},
		},
		{
			name: "bare_cd_home",
			tc:   &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"cd && ls"}`},
		},
		{
			name: "redirect_outside",
			tc:   &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"echo pwn >` + filepath.ToSlash(filepath.Join(outsideDir, "x")) + `"}`},
		},
		{
			name: "web_fetch",
			tc:   &protocol.AgentToolCall{Name: "WebFetch", Kind: "fetch", Input: `{"url":"https://example.com"}`},
		},
	}
	for _, tc := range escalated {
		t.Run("escalate/"+tc.name, func(t *testing.T) {
			if approves(open, tc.tc, tc.raw) {
				t.Fatal("expected escalation")
			}
		})
	}

	// Disabled when AutoApproveWorkdir is false (project approval_mode=ask or non-issue chat).
	if approves(protocol.AgentChatOpen{Cwd: workdir}, &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"ls -la"}`}, "") {
		t.Fatal("expected no auto-approve when AutoApproveWorkdir=false")
	}
	// Disabled outside Auto mode, whatever the hub asked for at Open.
	for _, mode := range []protocol.ApprovalMode{protocol.ApprovalModePlan, protocol.ApprovalModeAsk} {
		if _, ok := workdirAutoApproves(&open, mode, &protocol.AgentToolCall{Name: "Read", Kind: "read", Input: `{"path":"demo/README.md"}`}, nil); ok {
			t.Fatalf("mode=%s: expected no auto-approve", mode)
		}
	}

	// Symlink escape inside workdir pointing outside must escalate.
	if runtime.GOOS != "windows" {
		link := filepath.Join(demoDir, "escape")
		if err := os.Symlink(outsideDir, link); err == nil {
			tc := &protocol.AgentToolCall{Name: "Edit", Kind: "edit", Input: `{"file_path":"` + filepath.Join(link, "pwn.txt") + `"}`}
			if approves(open, tc, "") {
				t.Fatal("expected symlink escape to escalate")
			}
		}
	}
}

func TestResolveSessionWorkspaceRootsPerMachine(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home", "bryan")
	projectsDir := filepath.Join(home, "Projects")
	syreRepo := filepath.Join(projectsDir, "syre")
	siblingWT := filepath.Join(projectsDir, "syre-wt-autopilot")
	srcDir := filepath.Join(home, "src")
	managedIssueDir := filepath.Join(srcDir, ".syre", "checkouts", "SYR-12345")
	directHomeRepo := filepath.Join(home, "my-repo")
	customRoot := filepath.Join(t.TempDir(), "code")
	customRepo := filepath.Join(customRoot, "app")

	for _, d := range []string{syreRepo, siblingWT, managedIssueDir, directHomeRepo, customRepo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("managed_autopilot_allows_workdir_root", func(t *testing.T) {
		roots := ResolveSessionWorkspaceRoots(managedIssueDir, nil, WorkspaceRootConfig{
			WorkdirRoot: srcDir,
			ProbedRoots: []string{"Projects"},
			HomeDir:     home,
		})
		if len(roots) != 1 || !pathutil.Equal(roots[0], srcDir) {
			t.Fatalf("managed roots = %v, want [%s]", roots, srcDir)
		}
		// Operations under .syre/checkouts, .syre/clones, and sibling checkouts under srcDir auto-approve.
		clonesPath := filepath.Join(srcDir, ".syre", "clones", "demo", "README.md")
		dec := evaluateWorkdirPermissionWithHome(managedIssueDir, nil, roots, home, &protocol.AgentToolCall{
			Name:  "Read",
			Kind:  "read",
			Input: `{"path":"` + filepath.ToSlash(clonesPath) + `"}`,
		}, nil)
		if !dec.Allowed || dec.HardStop {
			t.Fatalf("expected managed clones access to auto-approve, got %+v", dec)
		}
	})

	t.Run("interactive_uses_local_probed_workspace_root_and_allows_sibling_worktree", func(t *testing.T) {
		roots := ResolveSessionWorkspaceRoots(syreRepo, nil, WorkspaceRootConfig{
			ProbedRoots: []string{"Projects", "src"},
			HomeDir:     home,
		})
		if len(roots) != 1 || !pathutil.Equal(roots[0], projectsDir) {
			t.Fatalf("probed roots = %v, want [%s]", roots, projectsDir)
		}
		// Creating/editing a sibling checkout inside ~/Projects auto-approves cleanly.
		dec := evaluateWorkdirPermissionWithHome(syreRepo, nil, roots, home, &protocol.AgentToolCall{
			Name:  "Bash",
			Kind:  "execute",
			Input: `{"command":"git worktree add ../syre-wt-autopilot -b feat/autopilot"}`,
		}, nil)
		if !dec.Allowed || dec.HardStop {
			t.Fatalf("expected sibling checkout creation inside ~/Projects to auto-approve, got %+v", dec)
		}
		// Cleaning up a sibling checkout strictly inside ~/Projects auto-approves.
		decRmSibling := evaluateWorkdirPermissionWithHome(syreRepo, nil, roots, home, &protocol.AgentToolCall{
			Name:  "Bash",
			Kind:  "execute",
			Input: `{"command":"rm -rf ../syre-wt-autopilot"}`,
		}, nil)
		if !decRmSibling.Allowed || decRmSibling.HardStop {
			t.Fatalf("expected sibling checkout cleanup inside ~/Projects to auto-approve, got %+v", decRmSibling)
		}
	})

	t.Run("configured_roots_override_probed_roots", func(t *testing.T) {
		roots := ResolveSessionWorkspaceRoots(customRepo, nil, WorkspaceRootConfig{
			ConfiguredRoots: []string{customRoot},
			ProbedRoots:     []string{"Projects"},
			HomeDir:         home,
		})
		if len(roots) != 1 || !pathutil.Equal(roots[0], customRoot) {
			t.Fatalf("configured roots = %v, want [%s]", roots, customRoot)
		}
	})

	t.Run("safety_guard_never_promotes_home_slash_or_drive_root", func(t *testing.T) {
		roots := ResolveSessionWorkspaceRoots(directHomeRepo, nil, WorkspaceRootConfig{
			ConfiguredRoots: []string{home, "~", "/", `C:\`, filepath.Dir(home)},
			ProbedRoots:     []string{"Projects", "src"},
			HomeDir:         home,
		})
		if len(roots) != 0 {
			t.Fatalf("expected nil workspace roots for repo directly in $HOME, got %v", roots)
		}
		// Falls back to the repo directory alone: in-repo edit allowed, sibling in $HOME hard-stopped.
		decIn := evaluateWorkdirPermissionWithHome(directHomeRepo, nil, roots, home, &protocol.AgentToolCall{
			Name:  "Edit",
			Kind:  "edit",
			Input: `{"file_path":"` + filepath.ToSlash(filepath.Join(directHomeRepo, "main.go")) + `"}`,
		}, nil)
		if !decIn.Allowed {
			t.Fatalf("expected edit inside ~/my-repo to auto-approve, got %+v", decIn)
		}
		decOut := evaluateWorkdirPermissionWithHome(directHomeRepo, nil, roots, home, &protocol.AgentToolCall{
			Name:  "Edit",
			Kind:  "edit",
			Input: `{"file_path":"` + filepath.ToSlash(filepath.Join(home, ".ssh", "config")) + `"}`,
		}, nil)
		if decOut.Allowed || !decOut.HardStop || decOut.HardStopReason != HardStopOutsideWorkspace {
			t.Fatalf("expected edit in ~/.ssh to hard-stop outside workspace, got %+v", decOut)
		}
	})
}

func TestWorkdirHardStopSafetyValves(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home", "bryan")
	wsRoot := filepath.Join(home, "src")
	repoDir := filepath.Join(wsRoot, "syre")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	roots := []string{wsRoot}

	hardStops := []struct {
		name   string
		tc     *protocol.AgentToolCall
		reason string
	}{
		{
			name:   "path_outside_workspace_root",
			tc:     &protocol.AgentToolCall{Name: "Read", Kind: "read", Input: `{"path":"` + filepath.ToSlash(filepath.Join(home, ".bashrc")) + `"}`},
			reason: HardStopOutsideWorkspace,
		},
		{
			name:   "rm_rf_workspace_root_absolute",
			tc:     &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"rm -rf '` + filepath.ToSlash(wsRoot) + `'"}`},
			reason: HardStopDestructiveRoot,
		},
		{
			name:   "rm_rf_workspace_root_relative_parent",
			tc:     &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"rm -rf .."}`},
			reason: HardStopDestructiveRoot,
		},
		{
			name:   "rm_rf_session_cwd_dot",
			tc:     &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"rm -rf ."}`},
			reason: HardStopDestructiveRoot,
		},
		{
			name:   "powershell_remove_item_workspace_root",
			tc:     &protocol.AgentToolCall{Name: "PowerShell", Kind: "execute", Input: `{"command":"Remove-Item -Recurse -Force '` + filepath.ToSlash(wsRoot) + `'"}`},
			reason: HardStopDestructiveRoot,
		},
		{
			name:   "sudo",
			tc:     &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"sudo apt-get update"}`},
			reason: HardStopPrivileged,
		},
		{
			name:   "git_push_force_main",
			tc:     &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"git push --force origin main"}`},
			reason: HardStopProtectedForcePush,
		},
		{
			name:   "git_push_force_release",
			tc:     &protocol.AgentToolCall{Name: "Bash", Kind: "execute", Input: `{"command":"git push -f origin release/1.0"}`},
			reason: HardStopProtectedForcePush,
		},
	}
	for _, tt := range hardStops {
		t.Run(tt.name, func(t *testing.T) {
			dec := evaluateWorkdirPermissionWithHome(repoDir, nil, roots, home, tt.tc, nil)
			if dec.Allowed {
				t.Fatalf("expected hard-stop denial, got allowed")
			}
			if !dec.HardStop || dec.HardStopReason != tt.reason {
				t.Fatalf("got (%v, %q), want (true, %q)", dec.HardStop, dec.HardStopReason, tt.reason)
			}
		})
	}

	// Non-hard-stop escalations (like WebFetch) escalate without HardStop=true.
	decFetch := evaluateWorkdirPermissionWithHome(repoDir, nil, roots, home, &protocol.AgentToolCall{
		Name:  "WebFetch",
		Kind:  "fetch",
		Input: `{"url":"https://example.com"}`,
	}, nil)
	if decFetch.Allowed || decFetch.HardStop {
		t.Fatalf("expected WebFetch to escalate normally (Allowed=false, HardStop=false), got %+v", decFetch)
	}
}
