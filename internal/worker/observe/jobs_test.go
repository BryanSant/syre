package observe

import "testing"

func TestJobOutputOK(t *testing.T) {
	for _, c := range []struct {
		agent, path, task string
		want              bool
	}{
		{"claude", "/private/var/tmp/claude-502/proj/sess/tasks/b1.output", "b1", true},
		{"claude", `C:\Users\dev\AppData\Local\Temp\claude-502\proj\sess\tasks\b1.output`, "b1", true},
		{"claude", `C:/Users/dev/AppData/Local/Temp/claude-502/proj/sess/tasks/b1.output`, "b1", true},
		{"claude", "/private/var/tmp/claude-502/proj/sess/tasks/b1.output", "b2", false}, // another job's file
		{"claude", "/etc/passwd", "b1", false},
		{"claude", "/var/tmp/claude-502/x/tasks/../../../../etc/b1.output", "b1", false}, // cleaned first
		{"claude", `C:\tmp\claude-502\x\tasks\..\..\..\..\etc\b1.output`, "b1", false},   // cleaned first (Windows)
		{"claude", "tasks/b1.output", "b1", false},                                       // relative
		{"claude", `C:claude-502\proj\tasks\b1.output`, "b1", false},                     // drive-relative
		{"nobody", "/private/var/tmp/claude-502/proj/sess/tasks/b1.output", "b1", false}, // no rule
	} {
		if got := JobOutputOK(c.agent, c.path, c.task); got != c.want {
			t.Errorf("JobOutputOK(%q, %q, %q) = %v, want %v", c.agent, c.path, c.task, got, c.want)
		}
	}
}
