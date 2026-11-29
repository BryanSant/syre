package activity

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestMergeJobs(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)
	long := "go test -count=1 ./... > /var/tmp/syre-gotest.log 2>&1; echo \"exit=$?\" >> /var/tmp/syre-gotest.log " + strings.Repeat("x", 300)
	reported := []protocol.BackgroundJob{
		{ID: "tb", Kind: protocol.JobShell, Command: "go  test ./...", State: protocol.JobRunning, StartedAt: t0},
		{ID: "tl", Kind: protocol.JobShell, Command: long, State: protocol.JobRunning, StartedAt: t0},
		{ID: "tn", Kind: protocol.JobShell, Command: "make e2e", State: protocol.JobRunning, StartedAt: t0},
		{ID: "ta", Kind: protocol.JobAgent, Title: "Survey", State: protocol.JobRunning, StartedAt: t0},
	}
	shells := []protocol.ShellInfo{
		{PID: 10, Command: "go test ./...", StartedAt: t0.Add(-time.Hour), Busy: true},               // an older run: not this job's
		{PID: 11, Command: "go test ./...", StartedAt: t0.Add(200 * time.Millisecond)},               // this one, idle
		{PID: 12, Command: string([]rune(normCommand(long))[:299]) + "…", StartedAt: t0, Busy: true}, // capped by the tracker
		{PID: 13, Command: "npx ng serve", StartedAt: t0.Add(-time.Minute), Busy: true},
	}
	subs := []protocol.SubagentActivity{
		{ID: "ta", Title: "Survey", State: protocol.ActivityWorking},
		{ID: "tz", Title: "Docs", State: protocol.ActivityThinking, Since: t0},
	}
	got := MergeJobs(reported, shells, subs)
	var lines []string
	for _, j := range got {
		lines = append(lines, j.ID+" "+j.State+" "+j.Source+" pid="+itoa(j.PID))
	}
	want := []string{
		"tb idle both pid=11",
		"tl running both pid=12",
		"tn running agent pid=0",
		"ta running agent pid=0",
		"tz thinking agent pid=0",
		"pid:10:" + itoa(int(t0.Add(-time.Hour).UnixMilli())) + " running process pid=10",
		"pid:13:" + itoa(int(t0.Add(-time.Minute).UnixMilli())) + " running process pid=13",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("jobs:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

func TestMergeJobsCapsFinishedFirst(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)
	var reported []protocol.BackgroundJob
	for i := range protocol.MaxJobs + 3 {
		j := protocol.BackgroundJob{ID: "j" + itoa(i), Kind: protocol.JobAgent, State: protocol.JobRunning}
		if i < 5 {
			j.State, j.EndedAt = protocol.JobDone, t0.Add(time.Duration(i)*time.Second)
		}
		reported = append(reported, j)
	}
	got := MergeJobs(reported, nil, nil)
	if len(got) != protocol.MaxJobs || got[0].ID != "j3" || got[1].ID != "j4" {
		t.Fatalf("kept %d jobs starting %s %s; want %d starting j3 j4 (the oldest finished dropped)", len(got), got[0].ID, got[1].ID, protocol.MaxJobs)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
