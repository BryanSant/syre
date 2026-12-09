package hubkey

import "testing"

func TestForcedCommandQuotesForTheRemoteShell(t *testing.T) {
	for _, tc := range []struct{ goos, exe, want string }{
		{"linux", "/home/me/.local/bin/syred", "/home/me/.local/bin/syred attach --allow=w1"},
		{"linux", "/opt/my apps/syred", "'/opt/my apps/syred' attach --allow=w1"},
		{"linux", `/opt/odd\dir/syred`, `'/opt/odd\dir/syred' attach --allow=w1`}, // sh does not take \ literally
		{"windows", `C:\syre\syred.exe`, `C:\syre\syred.exe attach --allow=w1`},
		{"windows", `C:\Program Files\syre\syred.exe`, `"C:\Program Files\syre\syred.exe" attach --allow=w1`},
	} {
		if got := ForcedCommand(tc.goos, tc.exe, []string{"w1"}); got != tc.want {
			t.Errorf("ForcedCommand(%s, %q) = %s, want %s", tc.goos, tc.exe, got, tc.want)
		}
	}
}
