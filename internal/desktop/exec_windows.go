package desktop

import (
	"os/exec"

	"github.com/BryanSant/syre/internal/executil"
)

// hideWindow keeps a console child (syre open) from flashing a console window.
func hideWindow(cmd *exec.Cmd) {
	executil.HideWindow(cmd)
}
