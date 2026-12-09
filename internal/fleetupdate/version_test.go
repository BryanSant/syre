package fleetupdate

import "testing"

func TestVersionMismatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		ctrl, worker string
		want         bool
	}{
		{"1.2.0", "1.2.0", false},
		{"v1.2.0", "1.2.0", false},
		{"1.2.0", " v1.2.0 ", false},
		{"1.2.0", "1.1.9", true},
		{"1.2.0", "", false},
		{"1.2.0", "dev", false},
		{"1.2.0", "DEV", false},
		{"dev", "1.2.0", false},
		{"", "1.2.0", false},
		{"dev", "dev", false},
		{"", "", false},
	}
	for _, c := range cases {
		if got := VersionMismatch(c.ctrl, c.worker); got != c.want {
			t.Errorf("VersionMismatch(%q, %q) = %v, want %v", c.ctrl, c.worker, got, c.want)
		}
	}
}
