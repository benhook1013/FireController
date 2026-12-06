//go:build !linux && !darwin

package reviewprocess

import "os"

func acquireSharedLoginLease(string) (func(), error) {
	return nil, os.ErrInvalid
}

const supportsIsolatedHomes = false

func openHomeFile(string, bool) (*os.File, error) {
	return nil, os.ErrInvalid
}
