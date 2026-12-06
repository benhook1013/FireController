//go:build linux || darwin

package reviewprocess

import (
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
// The lock serializes writeback, not child execution or operator file changes.
func acquireSharedLoginLease(home string) (func(), error) {
	if err := os.MkdirAll(home, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(home, sharedLoginLeaseName)
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	if f == nil {
		_ = unix.Close(fd)
		return nil, os.ErrInvalid
	}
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
	until := time.Now().Add(400 * time.Millisecond)
	for {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			if valid() {
				return func() { _ = f.Close() }, nil
			}
			err = os.ErrInvalid
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) || !time.Now().Before(until) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = f.Close()
	return nil, err
}

const supportsIsolatedHomes = true

func openHomeFile(path string, followLinks bool) (*os.File, error) {
	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK
	var fd int
	var err error
	if followLinks {
		fd, err = unix.Open(path, flags, 0)
	} else {
		parent, openErr := unix.Open(filepath.Dir(path), flags|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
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
