//go:build linux || darwin

package backupphase

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"syscall"
)

func tryLock(f *os.File) error { return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) }
func unlock(f *os.File) error  { return unix.Flock(int(f.Fd()), unix.LOCK_UN) }
func busy(e error) bool        { return errors.Is(e, unix.EWOULDBLOCK) || errors.Is(e, unix.EAGAIN) }

func trustedParentOwner(info os.FileInfo) bool {
	state, ok := info.Sys().(*syscall.Stat_t)
	return ok && trustedUID(state.Uid, uint32(os.Geteuid()))
}
