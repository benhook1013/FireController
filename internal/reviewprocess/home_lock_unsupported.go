//go:build !linux && !darwin

package reviewprocess

import (
	"context"
	"os"
)

func acquireSharedLoginLease(context.Context, string) (func(), error) {
	return nil, os.ErrInvalid
}

const supportsIsolatedHomes = false

func ownedRunHomeRoot(os.FileInfo) bool { return false }

func openHomeFile(string, bool) (*os.File, error) {
	return nil, os.ErrInvalid
}
