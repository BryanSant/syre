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

// A chat's reported background shells (SYR-5N1G2) come out of the activity as they are,
// and the publisher merges them with the process tree's shells, also on a shells-only
// update.
func TestChatJobsMergeWithShells(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)
	c := NewChat("c1")
	c.Observe(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking}, t0)
	if !c.Observe(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: &protocol.AgentJob{ToolCallID: "tb", TaskID: "b1", Kind: protocol.JobShell, Command: "go test ./...", Status: protocol.JobRunning}}, t0) {
		t.Fatal("a job start is a change")
	}
	a := c.Activity(t0)
	if len(a.Jobs) != 1 || a.Jobs[0].ID != "tb" || a.Jobs[0].State != protocol.JobRunning {
		t.Fatalf("reported jobs: %+v", a.Jobs)
	}

	var sent []protocol.SessionActivity
	p := NewPublisher(PublisherOptions{Now: func() time.Time { return t0 }, AfterFunc: func(time.Duration, func()) Timer { return stopTimer{} }},
		func(a protocol.SessionActivity) { sent = append(sent, a) })
	p.Update(a)
	p.SetShells("chat:c1", Shells{Count: 1, Busy: 1, List: []protocol.ShellInfo{{PID: 7, Command: "go test ./...", StartedAt: t0.Add(time.Second), Busy: true}}})
	p.Flush("chat:c1")
	last := sent[len(sent)-1]
	if len(last.Jobs) != 1 || last.Jobs[0].PID != 7 || last.Jobs[0].Source != protocol.JobSourceBoth {
		t.Fatalf("merged jobs: %+v", last.Jobs)
	}

	// It fails; the result stays a while, then the job leaves.
	exit := 2
	c.Observe(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: &protocol.AgentJob{TaskID: "b1", Status: protocol.JobFailed, ExitCode: &exit}}, t0.Add(time.Minute))
	if j := c.Activity(t0.Add(time.Minute)).Jobs; len(j) != 1 || j[0].State != protocol.JobFailed || *j[0].ExitCode != 2 {
		t.Fatalf("after it failed: %+v", j)
	}
	c.Observe(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking}, t0.Add(time.Minute+jobLinger))
	if j := c.Activity(t0.Add(time.Minute + jobLinger)).Jobs; len(j) != 0 {
		t.Fatalf("a finished job stayed past its linger: %+v", j)
	}
}

type stopTimer struct{}

func (stopTimer) Stop() bool { return true }

// A shell the agent named by pid (cursor) is matched whatever its command line: cursor
// runs commands through a shell whose own command line is a read loop.
func TestMergeJobsByPID(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)
	got := MergeJobs(
		[]protocol.BackgroundJob{{ID: "tc", Kind: protocol.JobShell, Command: "sleep 5; exit 2", State: protocol.JobRunning, StartedAt: t0, PID: 4242}},
		[]protocol.ShellInfo{{PID: 4242, Command: "zsh -c IFS= builtin read -r line <&5", StartedAt: t0, Busy: true}},
		nil)
	if len(got) != 1 || got[0].ID != "tc" || got[0].Source != protocol.JobSourceBoth || got[0].Command != "sleep 5; exit 2" {
		t.Fatalf("jobs: %+v", got)
	}
}
