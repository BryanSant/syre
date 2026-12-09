package auth

import "testing"

func TestIsLoopbackHost(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]bool{
		"127.0.0.1:5000": true,
		"[::1]:5000":     true,
		"::1":            true,
		"localhost":      true,
		"LOCALHOST:4200": true,
		"10.0.0.2:5000":  false,
		"":               false,
		":4200":          false,
		"0.0.0.0:4200":   false,
		"evil.example":   false,
	} {
		if got := IsLoopbackHost(in); got != want {
			t.Errorf("IsLoopbackHost(%q) = %v, want %v", in, got, want)
		}
	}
}
