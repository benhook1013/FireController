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
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		return true, err // no Git invocation started
	}
	group := command.Process.Pid
	err := command.Wait()
	return group > 0 && errors.Is(syscall.Kill(-group, 0), syscall.ESRCH), err
}
