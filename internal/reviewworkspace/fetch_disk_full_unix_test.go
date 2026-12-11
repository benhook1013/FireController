//go:build !windows

package reviewworkspace

import (
	"io/fs"
	"syscall"
	"testing"
)

func TestFetchFilesystemQuotaUsesBoundedSpaceRecovery(t *testing.T) {
	for _, tc := range []struct {
		cause    error
		capacity bool
	}{{syscall.EDQUOT, true}, {syscall.ENOSPC, true}, {syscall.EACCES, false}} {
		if got := fetchDiskFull(&fs.PathError{Op: "mkdir", Path: "fixture", Err: tc.cause}); got != tc.capacity {
			t.Fatalf("capacity classification for %v: %v", tc.cause, got)
		}
	}
}
