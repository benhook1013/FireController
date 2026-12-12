//go:build !unix && !windows

package reviewworkspace

import "os/exec"

func runFetchWithCustody(command *exec.Cmd) (bool, error) {
	if err := command.Start(); err != nil {
		return true, err
	}
	return false, command.Wait()
}
