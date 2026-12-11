package reviewworkspace

import (
	"io"
	"os"
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsFetchObservationKeepsPositiveDisposal(t *testing.T) {
	const childEnv = "FC_TEST_OBSERVE_FETCH_JOB_CHILD"
	if os.Getenv(childEnv) == "1" {
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		return
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	transferred := false
	defer func() {
		if !transferred {
			_ = windows.CloseHandle(job)
		}
	}()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "-test.run=^TestWindowsFetchObservationKeepsPositiveDisposal$")
	cmd.Env = append(os.Environ(), childEnv+"=1")
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = input.Close()
			_ = cmd.Wait()
		}
	}()
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	err = windows.AssignProcessToJobObject(job, process)
	_ = windows.CloseHandle(process)
	if err != nil {
		t.Fatal(err)
	}

	observe := observeFetchJob(job)
	transferred = true
	if observe() {
		t.Fatal("ordinary child has not finished but job was marked disposed")
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	waited = true
	if err != nil {
		t.Fatal(err)
	}
	if !waitFetchJobEmpty(job) || !observe() || !observe() {
		t.Fatal("completed job did not provide a durable positive observation")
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
