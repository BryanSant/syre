//go:build windows

package checkout

import (
	"fmt"
	"os"

	"github.com/BryanSant/syre/internal/protocol"
)

// link links dst to src: a symbolic link when this process may make one (Developer Mode,
// or the create-symbolic-link privilege), else a hard link for a file (the same volume
// only). A directory without symlinks, or a file on another volume, fails with what to
// do: a linked file is never copied, so the checkout cannot drift from its source.
func link(src, dst string) (protocol.LinkKind, error) {
	symErr := symlink(src, dst)
	if symErr == nil {
		return protocol.LinkSymlink, nil
	}
	fi, err := os.Stat(src)
	if err != nil {
		return "", err
	}
	if fi.IsDir() {
		return "", fmt.Errorf("symlink %s to the directory %s: %w; turn on Developer Mode (Settings > System > For developers) so syred can make symlinks, or link a file instead", dst, src, symErr)
	}
	if err := os.Link(src, dst); err != nil {
		return "", fmt.Errorf("link %s to %s: neither a symlink (%w) nor a hard link (%w) could be made; turn on Developer Mode (Settings > System > For developers), or keep the work root on the same drive as the checkout", dst, src, symErr, err)
	}
	return protocol.LinkHardlink, nil
}
