package controller

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// A test daemon's heartbeats carry its fixed vitals and nothing read from the host (a
// nearly full disk or a busy GPU would otherwise make the hub hold the tests' work).
func TestTestDaemonReportsOnlyFixedVitals(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv := mustNewServer(t, config.DefaultControllerConfig(), st, nil, "")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()

	const id = "fixed-vitals"
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/worker"
	wCfg.Credential = testMachineCredential(t, srv, id)
	wCfg.WorkerID, wCfg.Name = id, id
	daemon := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = daemon.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	var got *protocol.WorkerMetrics
	waitFor(t, 30*time.Second, "a heartbeat", func() bool {
		got = srv.Hub().WorkerMetrics(id)
		return got != nil
	})
	want := &protocol.WorkerMetrics{}
	testVitals(want)
	if got.CPUPercent != want.CPUPercent || got.LoadAvg != want.LoadAvg ||
		got.MemTotalMB != want.MemTotalMB || got.MemUsedMB != want.MemUsedMB ||
		got.SwapTotalMB != want.SwapTotalMB || got.SwapUsedMB != want.SwapUsedMB ||
		got.DiskTotalGB != want.DiskTotalGB || got.DiskFreeGB != want.DiskFreeGB ||
		got.GPUPercent != nil {
		t.Errorf("heartbeat vitals = %+v, want only the fixed %+v", *got, *want)
	}
}
