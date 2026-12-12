package reviewworkspace

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestFetchDiskFullRecognizesNativeWindowsErrors(t *testing.T) {
	for _, err := range []error{windows.ERROR_DISK_FULL, windows.ERROR_HANDLE_DISK_FULL} {
		if !fetchDiskFull(&os.PathError{Op: "write", Path: "private-fixture", Err: err}) {
			t.Fatalf("failed to classify wrapped disk-full error: %v", err)
		}
	}
	if fetchDiskFull(windows.ERROR_ACCESS_DENIED) {
		t.Fatal("misclassified a permission error as disk full")
	}
}
