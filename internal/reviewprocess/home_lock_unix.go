//go:build linux || darwin

package reviewprocess

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const sharedLoginLeaseName = ".firecontroller-review-login.lock"

// The configured HOME is trusted. Cooperating runners retain the same empty
// lease file in that HOME; never unlink it, even on exit or cancellation.
// Each caller opens its own file description. The lease serializes both
// snapshots and writeback, not child execution or operator changes.
func acquireSharedLoginLease(parent context.Context, home string) (func(), error) {
	ctx, cancel := context.WithTimeout(parent, 400*time.Millisecond)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ensurePrivateHomePath(home); err != nil {
		return nil, err
	}
	path := filepath.Join(home, sharedLoginLeaseName)
	f, err := openSharedLoginLease(path)
	if err != nil {
		return nil, err
	}
	fd := int(f.Fd())
	valid := func() bool {
		opened, err := f.Stat()
		if err != nil || !opened.Mode().IsRegular() || opened.Mode().Perm()&0077 != 0 {
			return false
		}
		owner, ok := opened.Sys().(*syscall.Stat_t)
		if !ok || owner.Uid != uint32(os.Geteuid()) || owner.Nlink != 1 {
			return false
		}
		current, err := os.Lstat(path)
		return err == nil && os.SameFile(opened, current)
	}
	if !valid() {
		_ = f.Close()
		return nil, os.ErrInvalid
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err = ctx.Err(); err != nil {
			break
		}
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			if !valid() {
				err = os.ErrInvalid
				break
			}
			if err = ctx.Err(); err == nil {
				return func() { _ = f.Close() }, nil
			}
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			break
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
		}
	}
	_ = f.Close()
	return nil, err
}

// Publish only a fully initialized inode. A failed or interrupted publisher
// can leave a private temporary file, but cannot leave an unusable lock name.
func openSharedLoginLease(path string) (*os.File, error) {
	const openFlags = unix.O_RDWR | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	openExisting := func() (*os.File, error) {
		fd, err := unix.Open(path, openFlags, 0)
		if err != nil {
			return nil, err
		}
		f := os.NewFile(uintptr(fd), path)
		if f == nil {
			_ = unix.Close(fd)
			return nil, os.ErrInvalid
		}
		return f, nil
	}
	if f, err := openExisting(); !errors.Is(err, unix.ENOENT) {
		return f, err
	}
	pending, err := os.CreateTemp(filepath.Dir(path), sharedLoginLeaseName+".pending-")
	if err != nil {
		return nil, err
	}
	if err = publishSharedLoginLease(pending, path); err == nil {
		return pending, nil
	}
	_ = pending.Close()
	_ = os.Remove(pending.Name())
	if errors.Is(err, unix.EEXIST) {
		return openExisting()
	}
	return nil, err
}

func publishSharedLoginLease(pending *os.File, path string) error {
	if err := pending.Chmod(0600); err != nil {
		return err
	}
	return publishHomeLeaseNoReplace(pending.Name(), path)
}

const supportsIsolatedHomes = true

func ownedRunHomeRoot(info os.FileInfo) bool {
	owner, ok := info.Sys().(*syscall.Stat_t)
	return ok && owner.Uid == uint32(os.Geteuid())
}

func openHomeFile(path string, followLinks bool) (*os.File, error) {
	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK
	var fd int
	var err error
	if followLinks {
		fd, err = unix.Open(path, flags, 0)
	} else {
		parent, openErr := unix.Open(filepath.Dir(path), homeParentAccessFlags|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
		if openErr != nil {
			return nil, openErr
		}
		defer unix.Close(parent)
		fd, err = unix.Openat(parent, filepath.Base(path), flags|unix.O_NOFOLLOW, 0)
	}
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = unix.Close(fd)
		return nil, os.ErrInvalid
	}
	return file, nil
}
