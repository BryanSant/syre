package deploy

import (
	"context"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/hublink"
	"github.com/BryanSant/syre/internal/worker/spool"
)

// fakeHost is the daemon as the module sees it.
type fakeHost struct {
	h       *harness
	refusal string
	mu      sync.Mutex
	sent    []protocol.Envelope
}

func (f *fakeHost) Send(msgType string, payload any) {
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		panic(err)
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		panic(err)
	}
	f.mu.Lock()
	f.sent = append(f.sent, env)
	f.mu.Unlock()
}

func (f *fakeHost) Refusal(string) string { return f.refusal }

func (f *fakeHost) Download(ctx context.Context, scope, digest, dst string) (int64, error) {
	return f.h.download(ctx, scope, digest, dst)
}

func (f *fakeHost) result(t *testing.T, deployID string) protocol.DeployResult {
	t.Helper()
	var res protocol.DeployResult
	waitUntil(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, env := range f.sent {
			if env.Type == protocol.MsgDeployResult {
				if r, err := protocol.DecodePayload[protocol.DeployResult](env); err == nil && r.DeployID == deployID {
					res = r
					return true
				}
			}
		}
		return false
	})
	return res
}

func envelope(t *testing.T, msgType string, payload any) protocol.Envelope {
	t.Helper()
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		t.Fatal(err)
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func TestModuleRegistersTheDeployProtocol(t *testing.T) {
	h := newHarness(t)
	host := &fakeHost{h: h}
	var r hublink.Registry
	m := NewModule(&r, host, Config{Root: h.root, UnitDir: h.unitDir, Runner: h.sd, NoHealthGrace: 10 * time.Millisecond}, nil)
	m.ap.refusal = ""
	for msg, class := range map[string]spool.Class{protocol.MsgDeployStatus: spool.ClassTaskEvent, protocol.MsgDeployResult: spool.ClassFinalStatus} {
		if c, ok := r.SpoolClass(msg); !ok || c != class {
			t.Fatalf("%s spooled %v %v", msg, c, ok)
		}
	}

	// Applied in the background, listed as active meanwhile.
	p := h.release("d1", "rl1", "v1")
	p.Services[0].Health.StartGraceMS = 300
	if !r.Dispatch(context.Background(), envelope(t, protocol.MsgDeployApply, p)) {
		t.Fatal("deploy.apply has no handler")
	}
	if got := r.Active()[ActiveKind]; !slices.Equal(got, []string{"d1"}) {
		t.Fatalf("active %v", got)
	}
	if res := host.result(t, "d1"); res.State != protocol.DeploySucceeded {
		t.Fatalf("result %+v", res)
	}
	waitUntil(t, func() bool { return len(r.Active()[ActiveKind]) == 0 })

	// deploy.rollback.
	if !r.Dispatch(context.Background(), envelope(t, protocol.MsgDeployRollback, protocol.DeployRollback{DeployID: "d1"})) {
		t.Fatal("deploy.rollback has no handler")
	}
	waitUntil(t, func() bool {
		host.mu.Lock()
		defer host.mu.Unlock()
		n := 0
		for _, env := range host.sent {
			if env.Type == protocol.MsgDeployResult {
				n++
			}
		}
		return n == 2
	})

	// The machine's policy refuses deploy work: failed, nothing touched.
	host.refusal = "this machine's role does not run deploy work"
	r.Dispatch(context.Background(), envelope(t, protocol.MsgDeployApply, h.release("d2", "rl2", "v2")))
	if res := host.result(t, "d2"); res.State != protocol.DeployFailed || !strings.Contains(res.Error, "does not run deploy work") {
		t.Fatalf("refused %+v", res)
	}
}

// A deploy a stopped syred left half applied is active until Start finished it.
func TestModuleStartRecoversInterruptedDeploys(t *testing.T) {
	h := newHarness(t)
	h.apply(h.release("d1", "rl1", "v1"))
	st := h.state()
	st.Op = &Op{Kind: OpApply, DeployID: "d2", Release: "rl1", From: "", Phase: PhaseSwitching}
	if err := saveState(h.env(), st); err != nil {
		t.Fatal(err)
	}
	host := &fakeHost{h: h}
	var r hublink.Registry
	gate := make(chan struct{})
	sd := &blockingRunner{fakeSystemd: h.sd, gate: gate}
	m := NewModule(&r, host, Config{Root: h.root, UnitDir: h.unitDir, Runner: sd, NoHealthGrace: 10 * time.Millisecond}, nil)
	m.ap.refusal = ""
	m.Start(context.Background())
	if got := r.Active()[ActiveKind]; !slices.Equal(got, []string{"d2"}) {
		t.Fatalf("active while recovering %v", got)
	}
	close(gate)
	if res := host.result(t, "d2"); res.State != protocol.DeployFailed || !res.RolledBack {
		t.Fatalf("recovered %+v", res)
	}
	waitUntil(t, func() bool { return len(r.Active()[ActiveKind]) == 0 })
}

// blockingRunner holds every command until gate is closed.
type blockingRunner struct {
	*fakeSystemd
	gate chan struct{}
}

func (b *blockingRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	<-b.gate
	return b.fakeSystemd.Run(ctx, name, args...)
}

// Off Linux the module refuses every deploy, saying why.
func TestModuleRefusesOffLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("deploys run here")
	}
	h := newHarnessAnyOS(t)
	host := &fakeHost{h: h}
	var r hublink.Registry
	NewModule(&r, host, Config{Root: filepath.Join(t.TempDir(), "d"), Runner: h.sd}, nil)
	r.Dispatch(context.Background(), envelope(t, protocol.MsgDeployApply, h.release("d1", "rl1", "v1")))
	if res := host.result(t, "d1"); res.State != protocol.DeployFailed || !strings.Contains(res.Error, "Linux machines only") {
		t.Fatalf("result %+v", res)
	}
	if h.sd.count("") != 0 {
		t.Fatal("ran the service manager")
	}
}
