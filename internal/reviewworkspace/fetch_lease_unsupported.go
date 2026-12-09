//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris && !windows

package reviewworkspace

import "os"

func tryFetchScratchLease(*os.File) error { return errConfiguration }

// Closing the sole opened descriptor releases the lease on this platform.
func unlockFetchScratchLease(*os.File) error { return nil }
