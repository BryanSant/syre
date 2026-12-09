package broker

import (
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestSelectPaths(t *testing.T) {
	t.Parallel()
	D, L := protocol.TransferPathDirect, protocol.TransferPathRelay
	cases := []struct {
		name string
		in   pathInput
		want []protocol.TransferPath
	}{
		{"direct then relay by default", pathInput{directTarget: "b"}, []protocol.TransferPath{D, L}},
		{"same-host guest skips direct and uses local relay", pathInput{directTarget: "b", sameHostGuest: true}, []protocol.TransferPath{L}},
		{"no address: relay", pathInput{}, []protocol.TransferPath{L}},
		{"recently unreachable: relay", pathInput{directTarget: "b", directUnreachable: true}, []protocol.TransferPath{L}},
		{"limited to relay", pathInput{directTarget: "b", allowed: []protocol.TransferPath{L}}, []protocol.TransferPath{L}},
		{"direct only", pathInput{directTarget: "b", allowed: []protocol.TransferPath{D}}, []protocol.TransferPath{D}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, skipped := selectPaths(c.in)
			if !slices.Equal(got, c.want) {
				t.Fatalf("paths %v, want %v (skipped %+v)", got, c.want, skipped)
			}
			for _, s := range skipped {
				if slices.Contains(got, s.Path) || !strings.HasPrefix(s.Error, "skipped: ") {
					t.Fatalf("skipped %+v with plan %v", s, got)
				}
			}
		})
	}
}
