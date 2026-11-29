package running

import "testing"

func TestParseStat(t *testing.T) {
	// The command name may hold spaces and parentheses.
	stat := "1234 (syre (x) y) S 1 1234 1234 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 9 0 987654 1000 10"
	if got, err := parseStat(stat); err != nil || got != "987654" {
		t.Fatalf("start %q, %v", got, err)
	}
	if _, err := parseStat("1234 (syre) Z 1 1234 1234 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 9 0 987654"); err == nil {
		t.Fatal("a zombie counted as running")
	}
}

func TestUnitOfCgroup(t *testing.T) {
	cg := "0::/user.slice/user-1000.slice/user@1000.service/app.slice/syre-hub-t1.service\n"
	if got := unitOfCgroup(cg); got != "syre-hub-t1.service" {
		t.Fatalf("unit %q", got)
	}
	for _, cg := range []string{
		"0::/user.slice/user-1000.slice/session-3.scope\n",
		"0::/system.slice/sshd.service\n",
		"0::/user.slice/user-1000.slice/user@1000.service/init.scope\n",
	} {
		if got := unitOfCgroup(cg); got != "" {
			t.Fatalf("%q: unit %q", cg, got)
		}
	}
}
