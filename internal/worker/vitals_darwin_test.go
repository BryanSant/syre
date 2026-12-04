//go:build darwin

package worker

import (
	"bufio"
	"bytes"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// TestVitalsDarwinMatchesVMStat checks the sysctl memory reading against Activity
// Monitor's "Memory Used" computed independently from vm_stat: (anonymous - purgeable)
// + wired + pages occupied by compressor. They should agree within a few percent of RAM;
// the remaining gap is compressor segment slack (vm.compressor_bytes_used counts the
// compressed bytes, vm_stat the whole pages holding them).
//
// The reference used to be active + wired + compressor pages. That is not Memory Used:
// "active" includes file-backed cache pages (reclaimable, not app memory) and leaves out
// inactive anonymous pages, so after heavy file I/O it ran 2+ GB above Memory Used and
// the test failed on a healthy machine (SYR-AW2E1).
func TestVitalsDarwinMatchesVMStat(t *testing.T) {
	out, err := exec.Command("vm_stat").Output()
	if err != nil {
		t.Skip("vm_stat:", err)
	}
	s := newVitalsSampler()
	var m protocol.WorkerMetrics
	s.sample(&m)
	pageSize := uint64(16384)
	var anonymous, purgeable, wired, compressed uint64
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		_, rhs, _ := strings.Cut(line, ":")
		v, _ := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(rhs), "."), 10, 64)
		switch {
		case strings.Contains(line, "page size of"):
			for _, f := range strings.Fields(line) {
				if n, err := strconv.ParseUint(f, 10, 64); err == nil && n >= 4096 {
					pageSize = n
				}
			}
		case strings.HasPrefix(line, "Anonymous pages:"):
			anonymous = v
		case strings.HasPrefix(line, "Pages purgeable:"):
			purgeable = v
		case strings.HasPrefix(line, "Pages wired down:"):
			wired = v
		case strings.HasPrefix(line, "Pages occupied by compressor:"):
			compressed = v
		}
	}
	if anonymous == 0 || wired == 0 {
		t.Skip("vm_stat output has no anonymous/wired page counts")
	}
	app := anonymous
	if purgeable < app {
		app -= purgeable
	}
	vmstatMB := (app + wired + compressed) * pageSize >> 20
	diff := int64(m.MemUsedMB) - int64(vmstatMB)
	t.Logf("sysctl used %d MB, vm_stat used %d MB (diff %d MB of %d MB)", m.MemUsedMB, vmstatMB, diff, m.MemTotalMB)
	if diff < 0 {
		diff = -diff
	}
	if uint64(diff) > m.MemTotalMB/10 {
		t.Fatalf("sysctl and vm_stat disagree by %d MB (> 10%% of RAM)", diff)
	}
}

func TestVitalsDarwinHostCPUTicks(t *testing.T) {
	s := newVitalsSampler()
	var m protocol.WorkerMetrics
	s.sample(&m)
	if !s.hasPrev {
		t.Fatal("expected prevTicks to be recorded")
	}
	prev := s.prevTicks
	// XNU updates HOST_CPU_LOAD_INFO at ~1 Hz; wait up to 2s for a tick advance.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		m = protocol.WorkerMetrics{}
		s.sample(&m)
		if s.hasLastCPU {
			break
		}
	}
	t.Logf("darwin ticks %v -> %v, cpu %.1f%% (loadavg %.2f)", prev, s.prevTicks, m.CPUPercent, m.LoadAvg)
	if !s.hasLastCPU || s.prevTicks == prev {
		t.Fatalf("host CPU ticks did not advance within 2s: %v", prev)
	}
	if m.CPUPercent < 0 || m.CPUPercent > 100 {
		t.Fatalf("cpu %v out of range", m.CPUPercent)
	}
}
