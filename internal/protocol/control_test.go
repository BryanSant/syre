package protocol

import "testing"

func TestNormalizeStopGraceS(t *testing.T) {
	cases := []struct {
		in   int
		want int
	}{
		{-5, DefaultStopGraceS},
		{0, DefaultStopGraceS},
		{1, 1},
		{10, 10},
		{300, 300},
		{301, MaxStopGraceS},
		{9999, MaxStopGraceS},
	}
	for _, tc := range cases {
		if got := NormalizeStopGraceS(tc.in); got != tc.want {
			t.Errorf("NormalizeStopGraceS(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}
