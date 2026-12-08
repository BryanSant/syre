package controller

import (
	"net/http"
	"testing"

	"github.com/BryanSant/syre/internal/config"
)

func TestNetworkAccessAPI(t *testing.T) {
	t.Parallel()
	srv, ts := newSecurityTestServer(t, func(c *config.ControllerConfig) {
		c.ListenAddr = "127.0.0.1:8420"
		c.NoAuth = false
		c.RecoveryKey = testRecoveryKey
	})
	srv.SetListenAddr("127.0.0.1:8420")

	var lastTarget string
	srv.SetNetworkRebinder(func(target string) (string, error) {
		lastTarget = target
		if target == ":8420" {
			return "[::]:8420", nil
		}
		return target, nil
	})

	// Initial state: loopback only, can toggle.
	var st NetworkStatus
	resp, raw := call(t, http.MethodGet, ts.URL+"/api/network", testRecoveryKey, nil, "", &st)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/network: %d %s", resp.StatusCode, raw)
	}
	if !st.LoopbackOnly || st.NetworkEnabled || !st.CanToggle {
		t.Fatalf("unexpected initial NetworkStatus: %+v", st)
	}

	// Enable network access.
	resp, raw = call(t, http.MethodPost, ts.URL+"/api/network/access", testRecoveryKey, nil, `{"enabled":true}`, &st)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/network/access enable: %d %s", resp.StatusCode, raw)
	}
	if lastTarget != ":8420" {
		t.Fatalf("rebinder target = %q, want :8420", lastTarget)
	}
	if !st.NetworkEnabled || st.LoopbackOnly {
		t.Fatalf("expected network enabled after toggle: %+v", st)
	}

	// Disable network access.
	resp, raw = call(t, http.MethodPost, ts.URL+"/api/network/access", testRecoveryKey, nil, `{"enabled":false}`, &st)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/network/access disable: %d %s", resp.StatusCode, raw)
	}
	if lastTarget != "127.0.0.1:8420" {
		t.Fatalf("rebinder target = %q, want 127.0.0.1:8420", lastTarget)
	}
	if st.NetworkEnabled || !st.LoopbackOnly {
		t.Fatalf("expected loopback after disable: %+v", st)
	}
}

func TestNetworkAccessRefusesNoAuth(t *testing.T) {
	t.Parallel()
	srv, ts := newSecurityTestServer(t, func(c *config.ControllerConfig) {
		c.ListenAddr = "127.0.0.1:8420"
		c.NoAuth = true
	})
	srv.SetListenAddr("127.0.0.1:8420")
	srv.SetNetworkRebinder(func(target string) (string, error) {
		t.Fatal("rebinder must not be called under --no-auth")
		return target, nil
	})

	resp, raw := call(t, http.MethodPost, ts.URL+"/api/network/access", "", nil, `{"enabled":true}`, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict under --no-auth, got %d %s", resp.StatusCode, raw)
	}
}
