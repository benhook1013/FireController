//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package reviewworkspace

import (
	"os"

	"golang.org/x/sys/unix"
)

// Require a nonblocking open before the descriptor-type/identity check.
// Regular files still use the existing bounded, context-aware reader.
const scratchPackReadFlags = os.O_RDONLY | unix.O_NONBLOCK
