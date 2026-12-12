//go:build linux || darwin

package backupphase

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func tryLock(f *os.File) error { return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) }
func busy(e error) bool        { return errors.Is(e, unix.EWOULDBLOCK) || errors.Is(e, unix.EAGAIN) }

func trustedParentOwner(info os.FileInfo) bool {
	state, ok := info.Sys().(*syscall.Stat_t)
	return ok && trustedUID(state.Uid, uint32(os.Geteuid()))
}

func sameOwner(a, b os.FileInfo) bool {
	x, ok := a.Sys().(*syscall.Stat_t)
	y, ok2 := b.Sys().(*syscall.Stat_t)
	return ok && ok2 && x.Uid == y.Uid
}
