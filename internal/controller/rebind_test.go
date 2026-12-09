package controller

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestSwapListenerRebindAndShutdown(t *testing.T) {
	t.Parallel()
	rawLn := listenOutsideEphemeral(t)
	port := rawLn.Addr().(*net.TCPAddr).Port
	swap := NewSwapListener(rawLn)

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}),
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(swap) }()

	client := &http.Client{Timeout: 3 * time.Second}
	checkOK := func(url string) {
		t.Helper()
		resp, err := client.Get(url)
		if err != nil {
			t.Fatalf("GET %s: %v", url, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "ok" {
			t.Fatalf("GET %s: status=%d body=%q", url, resp.StatusCode, body)
		}
	}

	url := "http://" + rawLn.Addr().String()
	checkOK(url)

	// Rebind from 127.0.0.1:<port> to :<port> (all interfaces) without restarting http.Server.
	newAddr, err := swap.Rebind(":" + strconv.Itoa(port))
	if err != nil {
		t.Fatalf("Rebind to wildcard failed: %v", err)
	}
	if newAddr.(*net.TCPAddr).Port != port {
		t.Fatalf("port changed: got %d want %d", newAddr.(*net.TCPAddr).Port, port)
	}

	// Existing keep-alive client and brand-new connections both work.
	checkOK(url)
	freshClient := &http.Client{Timeout: 3 * time.Second}
	resp, err := freshClient.Get(url)
	if err != nil {
		t.Fatalf("fresh GET after rebind: %v", err)
	}
	resp.Body.Close()

	// Rebind back to loopback.
	backAddr, err := swap.Rebind(rawLn.Addr().String())
	if err != nil {
		t.Fatalf("Rebind back to loopback failed: %v", err)
	}
	if !backAddr.(*net.TCPAddr).IP.IsLoopback() {
		t.Fatalf("expected loopback addr, got %s", backAddr)
	}
	checkOK(url)

	// Clean shutdown exits Serve cleanly.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Serve error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not exit after Shutdown")
	}
}

// listenOutsideEphemeral listens on a loopback port below every OS's ephemeral range
// (Linux 32768+, macOS and Windows 49152+). Rebind releases its port before binding it
// again: a port the kernel handed out for ":0" can meanwhile go to another test's
// outgoing connection, and the rebind then fails with "address already in use".
func listenOutsideEphemeral(t *testing.T) net.Listener {
	t.Helper()
	var err error
	for range 200 {
		var ln net.Listener
		if ln, err = net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(20000+rand.IntN(12000))); err == nil {
			return ln
		}
	}
	t.Fatalf("no free port outside the ephemeral range: %v", err)
	return nil
}
