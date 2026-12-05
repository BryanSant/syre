//go:build !windows

package worker

import (
	"slices"
	"testing"
)

func TestUTF8LocaleEnv(t *testing.T) {
	for _, c := range []struct {
		name string
		env  []string
		goos string
		want []string
	}{
		{"no locale (launchd, ssh)", []string{"PATH=/bin"}, "linux", []string{"LC_CTYPE=C.UTF-8"}},
		{"no locale on macOS", nil, "darwin", []string{"LC_CTYPE=UTF-8"}},
		{"C", []string{"LANG=C"}, "linux", []string{"LC_CTYPE=C.UTF-8"}},
		{"POSIX ctype over UTF-8 LANG", []string{"LANG=en_US.UTF-8", "LC_CTYPE=POSIX"}, "linux", []string{"LC_CTYPE=C.UTF-8"}},
		{"Latin-1", []string{"LANG=de_DE.ISO-8859-1"}, "linux", []string{"LC_CTYPE=C.UTF-8"}},
		{"UTF-8 LANG", []string{"LANG=en_US.UTF-8"}, "linux", nil},
		{"utf8 spelling", []string{"LANG=C.utf8"}, "linux", nil},
		{"UTF-8 ctype", []string{"LC_CTYPE=UTF-8"}, "darwin", nil},
		{"later entry wins", []string{"LANG=en_US.UTF-8", "LANG=C"}, "linux", []string{"LC_CTYPE=C.UTF-8"}},
		{"explicit LC_ALL respected", []string{"LC_ALL=C"}, "linux", nil},
		{"empty LC_ALL ignored", []string{"LC_ALL=", "LANG=C"}, "linux", []string{"LC_CTYPE=C.UTF-8"}},
	} {
		if got := utf8LocaleEnv(c.env, c.goos); !slices.Equal(got, c.want) {
			t.Errorf("%s: utf8LocaleEnv(%q, %s) = %q, want %q", c.name, c.env, c.goos, got, c.want)
		}
	}
}
