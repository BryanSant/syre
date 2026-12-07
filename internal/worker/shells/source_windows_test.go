//go:build windows

package shells

import (
	"os"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestSnapshotCarriesStartTimes: every process of the snapshot has its real start time
// and CPU, with no handle opened (a process the OS won't open used to start at zero and
// show as two thousand years old). This test process starts when GetProcessTimes says.
func TestSnapshotCarriesStartTimes(t *testing.T) {
	list, err := OSSource().Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var self *Proc
	zero := 0
	for i := range list {
		if list[i].Start.IsZero() && list[i].PID > 4 {
			zero++
		}
		if list[i].PID == os.Getpid() {
			self = &list[i]
		}
	}
	if self == nil {
		t.Fatal("this process is not in the snapshot")
	}
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(windows.CurrentProcess(), &created, &exited, &kernel, &user); err != nil {
		t.Fatal(err)
	}
	want := time.Unix(0, created.Nanoseconds())
	if d := self.Start.Sub(want); d < -time.Millisecond || d > time.Millisecond {
		t.Fatalf("start %v, want %v", self.Start, want)
	}
	if !self.CPUKnown || !self.IOKnown || self.Name == "" || self.PPID == 0 {
		t.Fatalf("self = %+v", *self)
	}
	if zero > 0 {
		t.Errorf("%d processes without a start time", zero)
	}
}
