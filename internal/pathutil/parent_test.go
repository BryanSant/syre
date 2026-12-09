package pathutil

import "testing"

func TestParentOf(t *testing.T) {
	for in, want := range map[string]string{
		`/home/b/src/repo`:   `/home/b/src`,
		`C:\Users\b\src\app`: `C:\Users\b\src`,
		`C:/Users/b\app`:     `C:/Users/b`,
		`repo`:               `repo`,
		`/repo`:              `/repo`,
		``:                   ``,
	} {
		if got := ParentOf(in); got != want {
			t.Errorf("ParentOf(%q) = %q, want %q", in, got, want)
		}
	}
}
