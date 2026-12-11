//go:build !unix && !windows

package reviewworkspace

import "os/exec"

func runFetchWithObservation(command *exec.Cmd) (bool, func() bool, error) {
	disposed, err := runFetchWithCustody(command)
	return disposed, nil, err
}
