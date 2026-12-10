package worker

import "testing"

// A hook event is reported by the syred of the machine it fired on, where several read
// one inbox.
func TestHookOfAnotherMachine(t *testing.T) {
	for _, c := range []struct {
		ev, here string
		want     bool
	}{
		{"net:[1]", "net:[1]", false},
		{"net:[2]", "net:[1]", true},
		{"", "net:[1]", false}, // written by a syred that did not say
		{"net:[2]", "", false}, // this machine shares no process table
	} {
		if got := hookOfAnotherMachine(HookEvent{Machine: c.ev}, c.here); got != c.want {
			t.Errorf("hookOfAnotherMachine(%q, here %q) = %v, want %v", c.ev, c.here, got, c.want)
		}
	}
}
