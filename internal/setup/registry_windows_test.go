//go:build windows

package setup

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestProtocolInRealRegistry registers the syre:// scheme in this user's real HKCU,
// checks Windows resolves it, and removes it again. It changes the registry, so it runs
// only with SYRE_TEST_HKCU=1 on a machine without an installed Syre.
func TestProtocolInRealRegistry(t *testing.T) {
	if os.Getenv("SYRE_TEST_HKCU") != "1" {
		t.Skip("set SYRE_TEST_HKCU=1 to change this user's registry")
	}
	reg := SystemRegistry()
	if _, ok, _ := reg.Values(ProtocolKey); ok {
		t.Skip("syre:// is already registered here; not touching it")
	}
	s := &Setup{
		Layout:   Layout{GOOS: "windows", BinDir: `C:\Syre Test`, SystemRoot: `C:\Windows`},
		Bin:      Binaries{Syre: `C:\Syre Test\syre.exe`},
		Registry: reg,
	}
	st := s.protocolStep()
	ctx := context.Background()
	if state, _ := st.check(ctx); state != Missing {
		t.Fatalf("before: %v", state)
	}
	if err := st.apply(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.remove(ctx) }()
	if state, detail := st.check(ctx); state != OK {
		t.Fatalf("after apply: %v %s", state, detail)
	}
	out, err := exec.Command("reg", "query", `HKCU\`+ProtocolKey, "/s").CombinedOutput()
	if err != nil {
		t.Fatalf("reg query: %v\n%s", err, out)
	}
	t.Logf("reg query:\n%s", out)
	for _, want := range []string{"URL Protocol", "URL:Syre", `"C:\Windows\System32\conhost.exe" --headless "C:\Syre Test\syre.exe" open`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("missing %q", want)
		}
	}
	if err := st.remove(ctx); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, ok, _ := reg.Values(ProtocolKey); ok {
		t.Error("key left after remove")
	}
	if out, err := exec.Command("reg", "query", `HKCU\`+ProtocolKey).CombinedOutput(); err == nil {
		t.Errorf("reg still finds it:\n%s", out)
	}
}
