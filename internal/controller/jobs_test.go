package controller

import (
	"context"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// An observed session's jobs arrive apart from its status (SYR-MVBMN): they land on its
// activity with readable shell summaries, and the session's next status report keeps
// them.
func TestObservedSessionJobsStayOnItsActivity(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	th.connectWorker(t, testWorkerInfo("w-obs", "dev-mac"), nil, "w-obs")
	status := func(s protocol.ChatStatus) {
		th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
			ExternalID: "s1", Agent: "claude", Cwd: "/w", Status: s, Source: "transcript", Activity: protocol.ActivityNew,
		})
	}
	status("working")
	task, err := th.st.GetExternalTask(ctx, "w-obs", "s1")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	jobs := protocol.ExternalSessionJobs{
		ExternalID: "s1", Shells: 1, ShellsBusy: 1,
		ShellList: []protocol.ShellInfo{{PID: 41, Command: "go test ./...", StartedAt: now, Busy: true, Since: now}},
		Jobs: []protocol.BackgroundJob{
			{ID: "tb", Kind: protocol.JobShell, Command: "go test ./...", State: protocol.JobRunning, PID: 41, StartedAt: now, Source: protocol.JobSourceBoth},
			{ID: "ta", Kind: protocol.JobAgent, Title: "Survey code", State: protocol.ActivityWorking, StartedAt: now},
		},
	}
	raw, err := protocol.NewEnvelope(protocol.MsgExternalSessionJobs, "", jobs)
	if err != nil {
		t.Fatal(err)
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	th.h.onExternalSessionJobs(ctx, &workerConn{id: "w-obs"}, env)

	a, ok := th.h.sessionActivity("task:" + task.ID)
	if !ok || len(a.Jobs) != 2 || a.Shells != 1 || len(a.ShellList) != 1 {
		t.Fatalf("jobs not on the activity: %+v", a)
	}
	if a.Jobs[0].Summary == "" {
		t.Fatalf("a shell job has no readable summary: %+v", a.Jobs[0])
	}
	status("awaiting_decision")
	if a, _ = th.h.sessionActivity("task:" + task.ID); a.State != protocol.ActivityAsking || len(a.Jobs) != 2 || a.Shells != 1 {
		t.Fatalf("a status report dropped the jobs: %+v", a)
	}

}
