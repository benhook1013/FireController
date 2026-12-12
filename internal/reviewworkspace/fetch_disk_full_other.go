//go:build !windows

package reviewworkspace

import (
	"errors"
	"syscall"
)

func fetchDiskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
