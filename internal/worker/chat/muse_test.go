package chat

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestMuseAccountEntry(t *testing.T) {
	home := isolateHome(t)
	r := NewAccountRegistry(AccountOptions{HomeDir: home, DisableWrappers: true, LookPath: fakeBins("/bin", "muse")})
	e, ok := r.Entry("muse")
	if !ok || e.Agent != "muse" || e.Binary != filepath.Join("/bin", "muse") || e.Label != "Muse" || !e.IsDefault {
		t.Fatalf("muse = %+v, %v", e, ok)
	}
	if args, ok := LoginCommandArgs("muse", "login"); !ok || !slices.Equal(args, []string{"login"}) {
		t.Errorf("login args = %v, %v", args, ok)
	}
	if !slices.Contains(ACPAgents(), "muse") || !slices.Contains(KnownAgents(), "muse") {
		t.Errorf("muse missing from ACPAgents %v / KnownAgents %v", ACPAgents(), KnownAgents())
	}
}

func TestACPCatalogMuse(t *testing.T) {
	init, res := loadFixture(t, "muse")
	if init.version() != "1.4.25" || !init.AgentCapabilities.MCPCapabilities.HTTP {
		t.Errorf("init = %+v", init)
	}
	cat := buildCatalog(res)
	ms := cat.Models()
	if len(ms) != 6 || cat.CurrentModel != "muse-spark-1.3-contributor" || cat.CurrentEffort != "xhigh" {
		t.Fatalf("catalog = %d models, current %q/%q", len(ms), cat.CurrentModel, cat.CurrentEffort)
	}
	m := modelByID(t, ms, "muse-spark-1.3")
	if effortIDs(m) != "xhigh" || m.DefaultEffort != "xhigh" || m.IsDefault {
		t.Errorf("muse-spark-1.3 = %+v", m)
	}
	if d := modelByID(t, ms, "muse-spark-1.3-contributor"); !d.IsDefault {
		t.Errorf("current model not the default: %+v", d)
	}
	sel, ok := cat.resolve("muse-ember-1.0", "")
	if !ok || sel.ModelID != "muse-ember-1.0" || sel.Effort != "xhigh" || sel.Note != "" {
		t.Errorf("resolve = %+v, %v", sel, ok)
	}
}

func TestMuseApprovalModes(t *testing.T) {
	ad := acpAdapters["muse"]
	if ad.DefaultApproval != "onRequest" {
		t.Fatalf("default = %q", ad.DefaultApproval)
	}
	_, res := loadFixture(t, "muse")
	for _, m := range res.Modes.AvailableModes {
		if _, ok := ad.approval(m.ID); !ok {
			t.Errorf("mode %q has no Syre approval", m.ID)
		}
	}
	if got := ad.approvalForACPMode("allowAll", "onRequest"); got != "allowAll" {
		t.Errorf("approvalForACPMode = %q", got)
	}
	if got := ad.argv(acpLaunch{Approval: "allowAll"}); !slices.Equal(got, []string{"acp", "--trust-workspace"}) {
		t.Errorf("argv = %v", got)
	}
}

func TestACPControlMuseModelAndMode(t *testing.T) {
	s, rec, logPath := openFake(t, fakeOpts{agent: "muse", fixture: "muse", scenario: "basic"}, protocol.AgentChatOpen{})
	ready := rec.waitKind(t, protocol.EventSessionReady)
	if ready.Model != "muse-spark-1.3-contributor" || ready.Effort != "xhigh" || ready.ApprovalMode != "onRequest" {
		t.Fatalf("ready = %+v", ready)
	}
	if err := s.Control(context.Background(), protocol.AgentChatControl{Model: "muse-wonder-1.0", ApprovalMode: "denyUnmatched"}); err != nil {
		t.Fatal(err)
	}
	rec.wait(t, "second ready", func(ev protocol.AgentChatEvent) bool {
		return ev.Kind == protocol.EventSessionReady && ev.Model == "muse-wonder-1.0" && ev.ApprovalMode == "denyUnmatched"
	})
	log := readLog(t, logPath)
	if !strings.Contains(log, "argv acp --trust-workspace") {
		t.Errorf("muse not launched as `acp --trust-workspace`: %s", log)
	}
	for _, want := range []string{`"configId":"model"`, `"value":"muse-wonder-1.0"`, `"modeId":"denyUnmatched"`} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %s", want)
		}
	}
	if strings.Contains(log, "session/set_model") {
		t.Errorf("muse has no session/set_model: %s", log)
	}
}

func TestParseMuseStatus(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		code      int
		want      string
	}{
		{"signed in, nothing observed", `{"allowance":null,"hint":null,"reason":"no_allowance","schemaVersion":1}`, 0, protocol.AuthOK},
		{"signed in with api key", `{"allowance":null,"hint":null,"reason":"api_key","schemaVersion":1}`, 0, protocol.AuthOK},
		{"signed in with usage", mustRead(t, "testdata/muse/usage.json"), 0, protocol.AuthOK},
		{"reason not_logged_in", `{"allowance":null,"hint":"Run muse login","reason":"not_logged_in","schemaVersion":1}`, 1, protocol.AuthLoggedOut},
		{"real muse 1.4.25 logged-out stderr", "\nmuse usage: not logged in: run `muse login` first", 1, protocol.AuthLoggedOut},
		{"message", "You are not signed in. Please log in with `muse login`.", 1, protocol.AuthLoggedOut},
		{"unrecognised", "boom", 2, protocol.AuthUnknown},
		{"empty", "", 0, protocol.AuthUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, _, _ := parseMuseStatus(tc.out, tc.code); got != tc.want {
				t.Errorf("state = %q, want %q", got, tc.want)
			}
		})
	}
	// End-to-end check: logged-out muse prints only to stderr with empty stdout.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if got, _, _ := museStatus(context.Background(), Account{Binary: exe, Env: map[string]string{"SYRE_FAKE_MUSE_USAGE": "logged_out_stderr"}}); got != protocol.AuthLoggedOut {
		t.Errorf("museStatus logged_out_stderr = %q, want %q", got, protocol.AuthLoggedOut)
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestMuseSessionPaths(t *testing.T) {
	home := t.TempDir()
	id := "01a22b67-0846-7b60-accd-d7aa70adef6e"
	day := filepath.Join(home, ".local", "share", "muse", "sessions", "2026", "11", "30", id)
	view := filepath.Join(home, ".local", "share", "muse", "sessions", ".msp-view-g12", id)
	other := filepath.Join(home, ".local", "share", "muse", "sessions", "2026", "11", "30", "01a22b67-ffff-7b60-accd-d7aa70adef6e")
	for _, p := range []string{day, view, other} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	got := acpAdapters["muse"].removeSessionFiles(Account{Env: map[string]string{"HOME": home}}, id, "")
	if len(got) != 2 {
		t.Fatalf("removed = %v", got)
	}
	for _, p := range []string{day, view} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s not removed", p)
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("another session was removed: %v", err)
	}
}
