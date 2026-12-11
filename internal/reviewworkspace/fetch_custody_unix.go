//go:build unix

package reviewworkspace

import (
	"errors"
	"os/exec"
	"syscall"
)

// The configured Git executable is trusted, uses fixed built-in commands and
// starts the HTTPS/pack children in its own group. Don't send a mutating
// signal to a numeric group: after Wait returns the ID could be reused.
// A reused ID can only withhold disposal, never establish it.
func runFetchWithCustody(command *exec.Cmd) (bool, error) {
	disposed, _, err := runFetchWithObservation(command)
	return disposed, err
}

func runFetchWithObservation(command *exec.Cmd) (bool, func() bool, error) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		return true, nil, err // no Git invocation started
	}
	group := command.Process.Pid
	err := command.Wait()
	if group <= 0 {
		return false, nil, err
	}
	observe := func() bool { return errors.Is(syscall.Kill(-group, 0), syscall.ESRCH) }
	if observe() {
		return true, nil, err
	}
	return false, observe, err
}
