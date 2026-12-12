package backupphase

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func tryLock(f *os.File) error {
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
}
func busy(e error) bool { return errors.Is(e, windows.ERROR_LOCK_VIOLATION) }

func trustedParentOwner(os.FileInfo) bool { return true }

func sameOwner(os.FileInfo, os.FileInfo) bool { return true }
