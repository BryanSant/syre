package observe

import (
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/scratch"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// storeCase builds one agent's session store holding a single finished session (no
// agent process runs) whose workspace is cwd ("" where the agent can leave none), and
// returns a constructor for a fresh source over it: a new instance is what a restarted
// syred starts with.
type storeCase struct {
	agent string
	make  func(t *testing.T, cwd string) func() Source
}

func noProcs() *argvProcs {
	return &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 1, Name: "launchd"}}}}
}

var storeCases = []storeCase{
	{"claude", func(t *testing.T, cwd string) func() Source {
		dir := t.TempDir()
		body := strings.ReplaceAll(string(readFixture(t)), "/work/demo", cwd)
		writeFile(t, filepath.Join(dir, "projects", "-work-demo", "s1.jsonl"), body, time.Now())
		return func() Source {
			return &ClaudeSource{Dirs: func() []ClaudeDir { return []ClaudeDir{{Dir: dir}} }, Procs: noProcs()}
		}
	}},
	{"codex", func(t *testing.T, cwd string) func() Source {
		home := t.TempDir()
		writeRollout(t, home, "01a22024-f31e-7fe0-acb5-f276bb5ffd41", cwd)
		return func() Source {
			return &CodexSource{Dirs: func() []CodexDir { return []CodexDir{{Dir: home}} }, Procs: noProcs(),
				OpenFiles: func(int) []string { return nil }, ListEvery: -1, ProcTTL: -1}
		}
	}},
	{"copilot", func(t *testing.T, cwd string) func() Source {
		home := t.TempDir()
		dir := filepath.Join(home, "session-state", "0452f1ef-0f0d-45f7-b54a-0235c95c06df")
		raw, err := os.ReadFile("testdata/copilot-events.jsonl")
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "events.jsonl"), strings.ReplaceAll(string(raw), "/work/demo", cwd), time.Now())
		writeFile(t, filepath.Join(dir, "workspace.yaml"), "id: 0452f1ef\ncwd: "+cwd+"\n", time.Now())
		return func() Source {
			return &CopilotSource{Dirs: func() []CopilotDir { return []CopilotDir{{Dir: home}} }, Procs: noProcs(), ProcTTL: -1}
		}
	}},
	{"grok 2.0", func(t *testing.T, cwd string) func() Source {
		home := t.TempDir()
		grokHostSession(t, home, "71ddaba2-aba1-43fd-bdbc-0552fdc1768f", "T", cwd, cursorUser("hi", ""), cursorText("a", "hello"))
		return func() Source {
			return &GrokSource{Dirs: func() []GrokDir { return []GrokDir{{Dir: home}} }, Procs: noProcs(), ListEvery: -1, ProcTTL: -1,
				OpenFiles: func(int) []string { return nil }}
		}
	}},
	{"grok", func(t *testing.T, cwd string) func() Source {
		home := t.TempDir()
		dir := filepath.Join(home, "sessions", chat.GrokCwdDir(cwd), "01a1a399-a50b-7571-991b-0254cde1b95a")
		raw, err := os.ReadFile("testdata/grok-updates.jsonl")
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "updates.jsonl"), string(raw), time.Now())
		b, _ := json.Marshal(map[string]any{"info": map[string]any{"cwd": cwd}, "session_summary": "Install claude"})
		writeFile(t, filepath.Join(dir, "summary.json"), string(b), time.Now())
		return func() Source {
			return &GrokSource{Dirs: func() []GrokDir { return []GrokDir{{Dir: home}} }, Procs: noProcs(),
				OpenFiles: func(int) []string { return nil }, ListEvery: -1, ProcTTL: -1}
		}
	}},
	{"muse", func(t *testing.T, cwd string) func() Source {
		data := t.TempDir()
		raw, err := os.ReadFile("testdata/muse/session.jsonl")
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(data, "sessions", "2026", "11", "30", "0a1b2c3d-1111-7222-8333-444455556666", "session.jsonl"),
			strings.ReplaceAll(string(raw), "/work/proj", cwd), time.Now())
		return func() Source {
			return &MuseSource{Dirs: func() []MuseDir { return []MuseDir{{Dir: data}} }, Procs: noProcs(),
				OpenFiles: func(int) []string { return nil }, ListEvery: -1, ProcTTL: -1}
		}
	}},
	{"agy", func(t *testing.T, cwd string) func() Source {
		dir := t.TempDir()
		f := newAgyFixture(t, dir, "conv-1", cwd)
		f.step(0, 14, agyDone, agyUserStep(int(time.Now().Unix())-30, "List the files"), nil)
		f.step(1, 15, agyDone, agyModelStep(int(time.Now().Unix())-29, "Two files."), nil)
		f.db.Close()
		return func() Source {
			return &AgySource{Dirs: func() []AgyDir { return []AgyDir{{Dir: dir}} }, Procs: noProcs(), ProcTTL: -1,
				OpenFiles: func(int) []string { return nil }, ProbeDir: chat.IsProbeDir}
		}
	}},
	{"pi", func(t *testing.T, cwd string) func() Source {
		dir := t.TempDir()
		raw, err := os.ReadFile("testdata/interrupt/pi-session.jsonl")
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, piCwdDirName(cwd), "2026-12-08T16-12-23-322Z_01a2566d-7399-7068-95f3-af81088c1d1d.jsonl"),
			strings.ReplaceAll(string(raw), "/work/proj", cwd), time.Now())
		return func() Source {
			return &PiSource{Dirs: func() []PiDir { return []PiDir{{Dir: dir}} }, Procs: noProcs(), ListEvery: -1, ProcTTL: -1}
		}
	}},
	{"opencode", func(t *testing.T, cwd string) func() Source {
		dir := t.TempDir()
		raw, err := os.ReadFile("testdata/opencode/tool-turn.json")
		if err != nil {
			t.Fatal(err)
		}
		writeOpencodeDB(t, dir, opencodeNow(t, raw, cwd))
		return func() Source {
			return &OpencodeSource{Dirs: func() []OpencodeDir { return []OpencodeDir{{Dir: dir}} }, Procs: noProcs(), ProcTTL: -1}
		}
	}},
	{"kiro", func(t *testing.T, cwd string) func() Source {
		home := t.TempDir()
		const id = "sess_9b5e755e-1552-4f0f-b4a5-a1f12a9e0127"
		dir := filepath.Join(home, "sessions", "93bc8e889e017115", id)
		meta, _ := json.Marshal(map[string]any{"id": id, "workspacePaths": []string{cwd}, "status": "idle"})
		writeFile(t, filepath.Join(dir, kiroSessionFile), string(meta), time.Now())
		writeFile(t, filepath.Join(dir, kiroMessagesFile), string(kiroRecordedLog(t)), time.Now())
		return func() Source {
			return &KiroSource{Dirs: func() []KiroDir { return []KiroDir{{Dir: home}} }, Procs: noProcs(), ProcTTL: -1}
		}
	}},
}

// newWork reports events that start new work: a prompt, or the agent working again.
func newWork(evs []protocol.AgentChatEvent) bool {
	for _, ev := range evs {
		if ev.Kind == protocol.EventUserMessage || ev.Kind == protocol.EventStatus && ev.Status == protocol.ChatStatusWorking {
			return true
		}
	}
	return false
}

// A restarted syred finds every source's finished sessions again. What it reports of
// them must let the daemon keep them ended: each is flagged Carried (an earlier run read
// it), has no live process, and carries no new work.
func TestRestartReportsFinishedSessionsAsCarried(t *testing.T) {
	ctx := context.Background()
	for _, c := range storeCases {
		t.Run(c.agent, func(t *testing.T) {
			mk := c.make(t, filepath.Join(t.TempDir(), "work"))
			offsets := filepath.Join(t.TempDir(), "observed-offsets.json")
			var before sink
			New(Config{Sources: []Source{mk()}, Emit: before.emit, Grace: -1, OffsetsPath: offsets}).Poll(ctx)
			if len(before.us) == 0 {
				t.Fatalf("the first run reported nothing")
			}
			for _, u := range before.us {
				if u.Carried {
					t.Fatalf("first run: carried %+v", u.Session)
				}
			}

			var after sink
			r := New(Config{Sources: []Source{mk()}, Emit: after.emit, Grace: -1, OffsetsPath: offsets})
			r.Poll(ctx)
			r.Poll(ctx)
			if len(after.us) == 0 {
				t.Fatalf("the restarted run reported nothing (the daemon decides; the registry still tells)")
			}
			for _, u := range after.us {
				if !u.Carried || u.Session.Live() || newWork(u.Events) {
					t.Fatalf("after a restart: carried=%v live=%v new work=%v (%d events) %+v",
						u.Carried, u.Session.Live(), newWork(u.Events), len(u.Events), u.Session)
				}
			}
		})
	}
}

// Syre's own probes run agents in scratch dirs: a session one leaves there is never
// reported, nor is a session with no workspace at all first seen while its agent is
// probed (agy's ACP probe leaves a conversation with none).
func TestProbeSessionsAreNeverReported(t *testing.T) {
	ctx := context.Background()
	for _, c := range storeCases {
		t.Run(c.agent, func(t *testing.T) {
			scratch, err := scratch.MkdirTemp("syre-acp-probe-" + c.agent + "-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(scratch) })
			cwd := scratch
			if c.agent == "agy" {
				cwd = "" // agy records no workspace for an ACP session
			}
			mk := c.make(t, cwd)
			probing := true
			var probeStart, probeEnd time.Time
			probeStart = time.Now().Add(-time.Second)
			var out sink
			r := New(Config{Sources: []Source{mk()}, Emit: out.emit, Grace: 10 * time.Millisecond,
				Managed:   func(s Session) bool { return s.Cwd != "" && chat.IsProbeDir(s.Cwd) },
				MayManage: func() bool { return probing },
				Probing:   func(agent string) bool { return probing && agent == c.agent },
				ProbedAt: func(agent string, at time.Time) bool {
					return agent == c.agent && !at.Before(probeStart) && (probeEnd.IsZero() || !at.After(probeEnd.Add(3*time.Second)))
				},
			})
			r.Poll(ctx)
			time.Sleep(20 * time.Millisecond)
			r.Poll(ctx)
			probing, probeEnd = false, time.Now()
			r.Poll(ctx)
			time.Sleep(20 * time.Millisecond)
			r.Poll(ctx)
			if len(out.us) != 0 {
				t.Fatalf("a probe's session was reported: %+v", out.us[0].Session)
			}
		})
	}
}

// A session nothing ties to a process or a directory waits while its agent is probed,
// and is reported once it gains a workspace; outside a probe it is reported at once.
func TestUnattributedSessionWaitsForTheProbe(t *testing.T) {
	ctx := context.Background()
	src, out, clk := newFake(), &sink{}, newClock()
	probing := true
	probeStart := clk.t
	r := New(Config{Sources: []Source{src}, Emit: out.emit, Now: clk.now, Grace: -1,
		Probing: func(string) bool { return probing },
		ProbedAt: func(_ string, at time.Time) bool {
			return !at.Before(probeStart) && at.Before(probeStart.Add(5*time.Second))
		},
	})
	src.write("p", "hello\n", clk.t)
	r.Poll(ctx)
	if len(out.us) != 0 || r.graceAt.IsZero() {
		t.Fatalf("reported while probing (or no wake-up): %v, wake %v", out.texts("p"), r.graceAt)
	}
	clk.add(time.Second)
	probing = false
	r.Poll(ctx)
	if len(out.us) != 0 {
		t.Fatalf("a session first seen during a probe, with no workspace, was reported: %v", out.texts("p"))
	}
	// It turns out to be someone's: its workspace becomes known.
	src.mu.Lock()
	src.cwd["p"] = "/work/demo"
	src.mu.Unlock()
	r.Poll(ctx)
	if got := out.texts("p"); !eq(got, "hello") {
		t.Fatalf("after its cwd is known: %v", got)
	}

	// Long after the probe: an unattributed session is reported straight away.
	clk.add(time.Minute)
	src.write("q", "hi\n", clk.t)
	r.Poll(ctx)
	if got := out.texts("q"); !eq(got, "hi") {
		t.Fatalf("outside a probe: %v", got)
	}
}

// Syre's agy -p /usage runs in a scratch dir: it is never matched to a conversation
// the user started, so that conversation doesn't take its process (whose parent is
// syred: the conversation would be hidden as Syre's own).
func TestAgyProbeProcessIsNotMatched(t *testing.T) {
	dir := t.TempDir()
	f := newAgyFixture(t, dir, "conv-1", "")
	f.step(0, 14, agyDone, agyUserStep(int(time.Now().Unix()), "hi"), nil)
	touchLock(t, dir, "conv-1")
	locks := &agyLocks{}
	locks.set("conv-1", true)
	scratch := filepath.Join(t.TempDir(), "syre-agy-usage-123")
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 1, Name: "launchd"}, {PID: 700, PPID: 1, Name: "syred"}, {PID: 701, PPID: 700, Name: "agy"}}}}
	src := &AgySource{Dirs: func() []AgyDir { return []AgyDir{{Dir: dir}} }, Procs: procs, ProcTTL: -1, LockProbe: locks.probe,
		Cwd: func(pid int) string { return map[int]string{701: scratch}[pid] }, ProbeDir: chat.IsProbeDir}
	got, err := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if err != nil || len(got) != 1 {
		t.Fatalf("discover: %+v %v", got, err)
	}
	if s := got[0]; s.PID == 701 || s.Cwd == scratch || !s.Alive {
		t.Fatalf("the probe's agy was matched to the user's conversation: %+v", s)
	}
}
