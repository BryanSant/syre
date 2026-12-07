//go:build !windows

package checkout

import (
	"fmt"

	"github.com/BryanSant/syre/internal/protocol"
)

// link links dst to src with a symbolic link.
func link(src, dst string) (protocol.LinkKind, error) {
	if err := symlink(src, dst); err != nil {
		return "", fmt.Errorf("symlink %s to %s: %w", dst, src, err)
	}
	return protocol.LinkSymlink, nil
}
