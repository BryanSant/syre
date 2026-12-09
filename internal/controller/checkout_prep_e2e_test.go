package controller

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/gitutil/gittest"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// prepOrigin is an external repo (a bare repository the machine clones by its path)
// whose main carries files, among them a .syre/checkout.toml.
func prepOrigin(t *testing.T, files map[string]string) string {
	t.Helper()
	origin := filepath.Join(t.TempDir(), "origin.git")
	gittest.Run(t, t.TempDir(), "init", "-q", "--bare", "-b", "main", origin)
	seed := filepath.Join(t.TempDir(), "seed")
	gittest.Run(t, t.TempDir(), "clone", "-q", origin, seed)
	for name, body := range files {
		p := filepath.Join(seed, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, seed, "add", "-A")
	gittest.Run(t, seed, "commit", "-q", "-m", "init")
	gittest.Run(t, seed, "push", "-q", "origin", "HEAD:main")
	return origin
}

// An issue's checkout is prepared before its agent starts: the repo's
// .syre/checkout.toml (read from the base commit) links .env to the machine's shared copy
// and runs the prepare script in the checkout, and the hub records what was done. A
// prepare script that fails fails the run with its digest: the agent never starts, the
// checkout is removed, and the issue waits for a person's decision.
func TestCheckoutPrepEndToEnd(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		if _, ok := drivers.DetectGitBash(); !ok {
			t.Skip("no Git Bash to run a shell prepare script")
		}
	}
	cs := newChatServer(t)
	ctx := context.Background()
	rest := func(method, path string, body any, want int) []byte {
		t.Helper()
		code, raw := cs.api(t, method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}
	good := prepOrigin(t, map[string]string{
		"README.md":           "api\n",
		".gitignore":          ".env\n.prepared\n",
		".syre/checkout.toml": "prepare = \".syre/prepare.sh\"\nlinked = [\".env\"]\n",
		".syre/prepare.sh":    "#!/bin/sh\nprintf '%s on %s' \"$SYRE_ISSUE\" \"$SYRE_BRANCH\" > .prepared\necho prepared\n",
	})
	bad := prepOrigin(t, map[string]string{
		"README.md":           "web\n",
		".syre/checkout.toml": "prepare = \"setup.sh\"\n",
		"setup.sh":            "#!/bin/sh\necho 'installing deps'\necho 'npm ERR! code E404' >&2\nexit 7\n",
	})

	var proj store.Project
	_ = json.Unmarshal(rest(http.MethodPost, "/api/projects", map[string]any{"name": "Prep", "autopilot": true}, http.StatusCreated), &proj)
	var api, web store.Repo
	_ = json.Unmarshal(rest(http.MethodPost, "/api/projects/"+proj.SID+"/repos", map[string]any{"name": "api", "remote_url": good}, http.StatusCreated), &api)
	_ = json.Unmarshal(rest(http.MethodPost, "/api/projects/"+proj.SID+"/repos", map[string]any{"name": "web", "remote_url": bad}, http.StatusCreated), &web)
	if err := cs.st.SetSettings(ctx, map[string]string{"default_agent": "mock"}); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	startSnapshotDaemon(t, cs, "w-a", root, t.TempDir())
	// The machine's shared .env for the repo (it has no checkout of its own).
	shared := filepath.Join(gitutil.LinkedSourceDir(root, api.ID), ".env")
	if err := os.MkdirAll(filepath.Dir(shared), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shared, []byte("TOKEN=shared\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	issue := func(title string, repo store.Repo) store.Issue {
		t.Helper()
		tk, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: title,
			Body: "mock_write notes.md done", Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock", Machine: "w-a"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
			t.Fatal(err)
		}
		return tk
	}

	// A prepared checkout.
	ok := issue("Prepared", api)
	cs.h.kickScheduler()
	waitFor(t, 60*time.Second, "the prepared issue's run in review", func() bool {
		cur, err := cs.st.GetIssue(ctx, ok.ID)
		return err == nil && cur.Status == store.IssueStatusReview
	})
	checkout := gitutil.CheckoutPath(root, ok.SID, "api")
	if b, err := os.ReadFile(filepath.Join(checkout, ".prepared")); err != nil || string(b) != ok.SID+" on syre/"+ok.SID {
		t.Fatalf(".prepared = %q, %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(checkout, ".env")); err != nil || string(b) != "TOKEN=shared\n" {
		t.Fatalf(".env = %q, %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(checkout, "notes.md")); err != nil || !strings.Contains(string(b), "done") {
		t.Fatalf("the agent's work: %q, %v", b, err)
	}
	var prep *protocol.CheckoutPrep
	waitFor(t, 10*time.Second, "the prep recorded on the hub", func() bool {
		tasks, _ := cs.st.ListTasksByIssue(ctx, ok.ID)
		for _, tk := range tasks {
			for _, wt := range tk.Checkouts {
				if wt.Prep != nil {
					prep = wt.Prep
				}
			}
		}
		return prep != nil
	})
	if prep.Prepare == nil || prep.Prepare.Exit != 0 || prep.Prepare.Script != ".syre/prepare.sh" || !strings.Contains(prep.Prepare.Output, "prepared") ||
		len(prep.Linked) != 1 || prep.Linked[0].Path != ".env" || prep.Linked[0].Source != shared {
		t.Fatalf("prep %+v (prepare %+v)", prep, prep.Prepare)
	}

	// A failing prepare script: the run fails before the agent starts. (The first issue
	// is done first: the project runs one issue at a time on the machine.)
	cur, err := cs.st.GetIssue(ctx, ok.ID)
	if err != nil {
		t.Fatal(err)
	}
	cur.Status = store.IssueStatusDone
	if _, err := cs.st.UpdateIssue(ctx, cur); err != nil {
		t.Fatal(err)
	}
	failing := issue("Not prepared", web)
	// The project went idle when its only issue was done: autopilot is turned on again.
	if _, err := cs.h.SetProjectAutopilot(ctx, proj.ID, true); err != nil {
		t.Fatal(err)
	}
	cs.h.SchedulePending(ctx)
	var attempt store.Attempt
	waitForState(t, 60*time.Second, "the failed prep's attempt", func() bool {
		rows, _ := cs.st.ListAttempts(ctx, failing.ID, "")
		for _, a := range rows {
			if a.Status == store.AttemptFailed {
				attempt = a
				return true
			}
		}
		return false
	}, func() string {
		cur, _ := cs.st.GetIssue(ctx, failing.ID)
		rows, _ := cs.st.ListAttempts(ctx, failing.ID, "")
		chats, _ := cs.st.ListChatSessionsByIssue(ctx, failing.ID)
		var evs []string
		for _, c := range chats {
			list, _ := cs.st.ListChatEvents(ctx, c.ID, 0, 50)
			for _, e := range list {
				evs = append(evs, string(e.Kind)+" "+e.JSON)
			}
		}
		return fmt.Sprintf("issue %s lease %+v attempts %+v events %v", cur.Status, cur.Lease, rows, evs)
	})
	if attempt.FailureCategory != protocol.ErrKindPrepare {
		t.Fatalf("attempt %+v", attempt)
	}
	waitFor(t, 10*time.Second, "the issue waiting for a decision", func() bool {
		cur, err := cs.st.GetIssue(ctx, failing.ID)
		return err == nil && cur.Status == store.IssueStatusAwaitingDecision
	})
	if _, err := os.Stat(gitutil.CheckoutPath(root, failing.SID, "web")); !os.IsNotExist(err) {
		t.Fatalf("the half-prepared checkout is left: %v", err)
	}
	chats, _ := cs.st.ListChatSessionsByIssue(ctx, failing.ID)
	for _, c := range chats {
		evs, _ := cs.st.ListChatEvents(ctx, c.ID, 0, 200)
		for _, e := range evs {
			if e.Kind == protocol.EventMessage || e.Kind == protocol.EventSessionReady {
				t.Fatalf("the agent started: %s %s", e.Kind, e.JSON)
			}
			if e.Kind == protocol.EventError && (!strings.Contains(e.JSON, "exited 7") || !strings.Contains(e.JSON, "npm ERR! code E404")) {
				t.Fatalf("the error says %s", e.JSON)
			}
		}
	}
}
