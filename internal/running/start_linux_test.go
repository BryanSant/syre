package running

import "testing"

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
