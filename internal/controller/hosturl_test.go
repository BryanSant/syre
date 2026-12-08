package controller

import (
	"net/http"
	"net/netip"
	"testing"

	"github.com/BryanSant/syre/internal/config"
)

func TestRankInterfaceCandidatesFiltersVirtualAdapters(t *testing.T) {
	t.Parallel()
	ifaces := []ifaceAddr{
		{Name: "vEthernet (WSL (Hyper-V firewall))", Addr: netip.MustParseAddr("172.24.16.1")},
		{Name: "docker0", Addr: netip.MustParseAddr("172.17.0.1")},
		{Name: "br-8f3c1a", Addr: netip.MustParseAddr("172.18.0.1")},
		{Name: "Ethernet", Addr: netip.MustParseAddr("192.168.1.42")},
		{Name: "Tailscale", Addr: netip.MustParseAddr("100.80.12.3")},
	}
	got := rankInterfaceCandidates(ifaces, netip.MustParseAddr("192.168.1.42"))
	if len(got) != 2 {
		t.Fatalf("got %v, want [192.168.1.42 100.80.12.3]", got)
	}
	if got[0].String() != "192.168.1.42" || got[1].String() != "100.80.12.3" {
		t.Fatalf("unexpected order: %v", got)
	}
}

func TestReachableCandidatesCases(t *testing.T) {
	t.Parallel()
	ifaces := []ifaceAddr{
		{Name: "vEthernet (WSL)", Addr: netip.MustParseAddr("172.20.0.1")},
		{Name: "eth0", Addr: netip.MustParseAddr("192.168.1.50")},
		{Name: "tailscale0", Addr: netip.MustParseAddr("100.64.1.9")},
		{Name: "eth1", Addr: netip.MustParseAddr("203.0.113.10")},
	}
	defRoute := netip.MustParseAddr("192.168.1.50")

	t.Run("loopback without public url is loopback-only", func(t *testing.T) {
		cands, lo := reachableCandidatesWith("127.0.0.1:8420", "", "", ifaces, defRoute)
		if !lo || len(cands) != 0 {
			t.Fatalf("got cands=%+v lo=%v, want empty and loopbackOnly=true", cands, lo)
		}
	})

	t.Run("loopback with tailscale serve request host is not loopback-only", func(t *testing.T) {
		cands, lo := reachableCandidatesWith("127.0.0.1:8420", "", "https://desk.example.ts.net", ifaces, defRoute)
		if lo || len(cands) != 1 || cands[0].BaseURL != "https://desk.example.ts.net" || cands[0].InsecurePublic {
			t.Fatalf("got cands=%+v lo=%v", cands, lo)
		}
	})

	t.Run("wildcard enumerates LAN, Tailscale, and Public IP", func(t *testing.T) {
		cands, lo := reachableCandidatesWith(":8420", "", "", ifaces, defRoute)
		if lo {
			t.Fatal("expected loopbackOnly=false")
		}
		if len(cands) != 3 {
			t.Fatalf("got %d candidates: %+v", len(cands), cands)
		}
		if cands[0].Kind != "lan" || cands[0].BaseURL != "http://192.168.1.50:8420" || cands[0].InsecurePublic {
			t.Fatalf("cand[0] = %+v", cands[0])
		}
		if cands[1].Kind != "tailscale" || cands[1].BaseURL != "http://100.64.1.9:8420" || cands[1].InsecurePublic {
			t.Fatalf("cand[1] = %+v", cands[1])
		}
		if cands[2].Kind != "public_ip" || cands[2].BaseURL != "http://203.0.113.10:8420" || !cands[2].InsecurePublic {
			t.Fatalf("cand[2] = %+v", cands[2])
		}
	})
}

func TestIsInsecurePublicURL(t *testing.T) {
	t.Parallel()
	cases := []struct {
		url  string
		want bool
	}{
		{"http://203.0.113.5:8420", true},
		{"http://syre.example.com:8420", true},
		{"https://syre.example.com", false},
		{"https://203.0.113.5:8420", false},
		{"http://192.168.1.42:8420", false},
		{"http://10.0.0.5:8420", false},
		{"http://100.80.12.3:8420", false},
		{"http://desk.example.ts.net:8420", false},
		{"http://mybox.local:8420", false},
		{"http://mybox:8420", false},
		{"http://127.0.0.1:8420", false},
		{"http://localhost:8420", false},
	}
	for _, tc := range cases {
		if got := IsInsecurePublicURL(tc.url); got != tc.want {
			t.Errorf("IsInsecurePublicURL(%q) = %v, want %v", tc.url, got, tc.want)
		}
	}
}

func TestPairingCodeCandidatesAPI(t *testing.T) {
	origAddrs, origRoute := hostAddrsFn, defaultRouteFn
	defer func() {
		hostAddrsFn, defaultRouteFn = origAddrs, origRoute
	}()
	hostAddrsFn = func() []ifaceAddr {
		return []ifaceAddr{
			{Name: "eth0", Addr: netip.MustParseAddr("192.168.1.42")},
			{Name: "tailscale0", Addr: netip.MustParseAddr("100.80.12.3")},
		}
	}
	defaultRouteFn = func() netip.Addr { return netip.MustParseAddr("192.168.1.42") }

	srv, ts := newSecurityTestServer(t, func(c *config.ControllerConfig) {
		c.ListenAddr = ":8420"
		c.NoAuth = false
		c.RecoveryKey = testRecoveryKey
	})
	srv.SetListenAddr("[::]:8420")

	var pc PairingCode
	resp, raw := call(t, http.MethodPost, ts.URL+"/api/pairing-codes", testRecoveryKey, nil, `{}`, &pc)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/pairing-codes: %d %s", resp.StatusCode, raw)
	}
	if pc.LoopbackOnly {
		t.Fatal("expected LoopbackOnly=false")
	}
	if len(pc.Candidates) != 2 {
		t.Fatalf("expected 2 candidates, got %+v", pc.Candidates)
	}
	if pc.Candidates[0].Kind != "lan" || pc.Candidates[1].Kind != "tailscale" {
		t.Fatalf("unexpected candidates: %+v", pc.Candidates)
	}
	if pc.Candidates[0].QR.Size == 0 || pc.Candidates[1].QR.Size == 0 {
		t.Fatalf("expected QR SVGs on each candidate")
	}
}
