package sshutil

import "testing"

// A failed attach says whether the host was unreachable (re-dial quietly) or reachable
// with its syred down (restart it).
func TestClassifyAttachFailure(t *testing.T) {
	for msg, want := range map[string]AttachFailure{
		"Error: syred is not running here (no socket at /home/me/.syre/w.sock): dial unix /home/me/.syre/w.sock: connect: no such file or directory": AttachDaemonDown,
		"sh: 1: /home/me/.local/bin/syred: not found":                                       AttachDaemonDown,
		"bash: line 1: /home/me/.local/bin/syred: No such file or directory":                AttachDaemonDown,
		"ssh: connect to host box port 22: Connection refused":                              AttachUnreachable,
		"ssh: connect to host box port 22: Operation timed out":                             AttachUnreachable,
		"ssh: Could not resolve hostname box: nodename nor servname provided, or not known": AttachUnreachable,
		"me@box: Permission denied (publickey).":                                            AttachUnreachable,
		"Host key verification failed.":                                                     AttachUnreachable,
		"Connection closed by 10.0.0.5 port 22":                                             AttachUnreachable,
		"syred is already in use by another hub (hub-1); stop syred on this machine first":  AttachInUse,
		"failed to WebSocket dial: context deadline exceeded":                               AttachFailureOther,
		"": AttachFailureOther,
	} {
		if got := ClassifyAttachFailure(msg); got != want {
			t.Errorf("ClassifyAttachFailure(%q) = %s, want %s", msg, got, want)
		}
	}
}

func TestAttachedOtherHub(t *testing.T) {
	connected := "  Running    : yes\n  Link       : connected\n  Transport  : ssh (local socket)\n  Hub        : hub-a\n"
	if got := attachedOtherHub(connected, "hub-b"); got != "hub-a" {
		t.Fatalf("other hub = %q, want hub-a", got)
	}
	if got := attachedOtherHub(connected, "hub-a"); got != "" {
		t.Fatalf("same hub = %q, want empty", got)
	}
	waiting := "  Running    : yes\n  Link       : waiting for the hub\n  Transport  : local socket\n"
	if got := attachedOtherHub(waiting, "hub-b"); got != "" {
		t.Fatalf("waiting = %q, want empty", got)
	}
	stopped := "  Running    : no\n  Link       : not running (pid 123 is gone; last state connected)\n  Hub        : hub-a\n"
	if got := attachedOtherHub(stopped, "hub-b"); got != "" {
		t.Fatalf("stopped = %q, want empty", got)
	}
}
