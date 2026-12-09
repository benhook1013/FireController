//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package reviewworkspace

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func tryFetchScratchLease(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return errFetchScratchLeaseBusy
	}
	return err
}

// Closing the sole opened descriptor releases the lease on this platform.
func unlockFetchScratchLease(*os.File) error { return nil }
