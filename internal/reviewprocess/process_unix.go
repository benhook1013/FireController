//go:build unix

package reviewprocess

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

const processGroupsSupported = true

// The started child is its own process group leader. Cancellation and final
// cleanup target only that owned group, including inherited-pipe descendants.
func configureOwnedProcess(command *exec.Cmd) (func() (bool, error), error) {
	if command == nil || command.Process != nil {
		return nil, processError("configuration_invalid", false)
	}
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	kill := func() error {
		// Start failures have no owned group. Never signal PID/group zero, which
		// denotes the caller's own process group rather than the review's group.
		if command.Process == nil || command.Process.Pid <= 0 {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	command.Cancel = kill
	return func() (bool, error) {
		err := kill()
		if errors.Is(err, os.ErrProcessDone) {
			return true, err
		}
		if err != nil {
			return false, err
		}
		return ownedGroupAbsent(command.Process.Pid, syscall.Kill)
	}, nil
}

// A successful kill acknowledges delivery, not exit. Signal zero is a
// non-mutating existence check: only ESRCH proves the group is absent.
// A group that is still present (even if only a zombie remains), or cannot
// be observed, must not authorize isolated home removal or writeback.
func ownedGroupAbsent(pid int, signal func(int, syscall.Signal) error) (bool, error) {
	if pid <= 0 {
		return false, os.ErrInvalid
	}
	err := signal(-pid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return true, nil
	}
	return false, err
}
