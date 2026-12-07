package worker

import (
	"os"
	"testing"

	"github.com/BryanSant/syre/internal/worker/observe"
)

// A copilot session's async shells and sub-agents become its jobs, each ending as its
// records say (observe/testdata/copilot-jobs.jsonl): the stopped shell killed, the two
// that exit non-zero failed, the sub-agents done and failed. The sync shell is no job.
func TestObservedCopilotJobs(t *testing.T) {
	raw, err := os.ReadFile("observe/testdata/copilot-jobs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	f := newJobsFixture(t)
	f.s.Agent = "copilot"
	f.o.mu.Lock()
	f.o.applyJobEvents(f.s, observe.CopilotEvents(f.s.ID, raw))
	f.o.mu.Unlock()
	got := jobLines(f.tick())
	want := "call_sh0 shell killed\ncall_sh1 shell failed exit\ncall_task_bg subagent done\n" +
		"call_sh2 shell failed exit\ncall_task_fg subagent failed"
	if got != want {
		t.Fatalf("jobs:\n%s\nwant:\n%s", got, want)
	}
}
