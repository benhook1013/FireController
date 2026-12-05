//go:build !linux && !darwin

package reviewprocess

import "os"

func acquireSharedLoginLease(string) (func(), error) {
	return nil, os.ErrInvalid
}
