package reviewworkspace

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsFetchObservationKeepsPositiveDisposal(t *testing.T) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	observe := observeFetchJob(job)
	if !observe() || !observe() {
		t.Fatal("empty job did not provide a durable positive observation")
	}
}

func TestFetchDiskFullRecognizesWrappedWindowsQuota(t *testing.T) {
	quota := &os.LinkError{Op: "link", Err: windows.ERROR_DISK_QUOTA_EXCEEDED}
	if !fetchDiskFull(quota) {
		t.Fatal("wrapped quota exhaustion did not enter bounded disk reclamation")
	}
	denied := &os.LinkError{Op: "link", Err: windows.ERROR_ACCESS_DENIED}
	if fetchDiskFull(denied) {
		t.Fatal("access denial was classified as storage exhaustion")
	}
}
