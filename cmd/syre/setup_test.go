package main

import "testing"

func TestListenURL(t *testing.T) {
	for addr, want := range map[string]string{
		":8421":          "http://127.0.0.1:8421",
		"0.0.0.0:9000":   "http://127.0.0.1:9000",
		"[::]:9000":      "http://127.0.0.1:9000",
		"127.0.0.1:8422": "http://127.0.0.1:8422",
		"8420":           "",
	} {
		if got := listenURL(addr); got != want {
			t.Errorf("listenURL(%q) = %q, want %q", addr, got, want)
		}
	}
}
