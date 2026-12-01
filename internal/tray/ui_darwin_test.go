package tray

import (
	"path/filepath"
	"testing"

	"github.com/BryanSant/syre/internal/syrehome"
)

func TestQuitMsgQuitsSyreAppForDefaultHome(t *testing.T) {
	def, err := syrehome.Default()
	if err != nil {
		t.Skip(err)
	}
	if m := quitMsg(def); m.Type != "quit" || m.App != AppBundleID {
		t.Errorf("default home: %+v", m)
	}
	if m := quitMsg(filepath.Join(t.TempDir(), "other")); m.Type != "quit" || m.App != "" {
		t.Errorf("another home quits Syre.app: %+v", m)
	}
}
