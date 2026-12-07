package worker

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// Every agent the daemon observes comes with a recording of a user interrupting it
// (observe/testdata/interrupt/manifest.json, read by observe's
// TestRecordedInterruptsEndTheTurn), or an entry saying why there is none yet.
func TestEveryObservedAgentHasAnInterruptRecording(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("observe", "testdata", "interrupt", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var recs []struct {
		Agent   string `json:"agent"`
		File    string `json:"file"`
		Missing string `json:"missing"`
	}
	if err := json.Unmarshal(raw, &recs); err != nil {
		t.Fatal(err)
	}
	covered := map[string]bool{}
	for _, r := range recs {
		if r.File == "" && r.Missing == "" {
			t.Errorf("%s: an entry needs a recording or the reason it has none", r.Agent)
		}
		covered[r.Agent] = true
	}
	o := newObservedSessions(observedConfig{Fresh: true}, func(protocol.ExternalSessionPayload) {})
	if len(o.sources) == 0 {
		t.Fatal("no sources registered")
	}
	for _, src := range o.sources {
		if !covered[src.Agent()] {
			t.Errorf("observed agent %q has no interrupt recording in the manifest", src.Agent())
		}
	}
}
