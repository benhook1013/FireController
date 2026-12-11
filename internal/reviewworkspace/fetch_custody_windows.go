package reviewworkspace

import (
	"errors"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Start suspended so not even the first Git instruction can run unowned.
// The job owns the whole process tree and is the writer-disposal witness.
func runFetchWithCustody(command *exec.Cmd) (bool, error) {
	disposed, _, err := runFetchWithObservation(command)
	return disposed, err
}

func runFetchWithObservation(command *exec.Cmd) (bool, func() bool, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return true, nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = windows.CloseHandle(job)
		}
	}()
	finish := func(err error) (bool, func() bool, error) {
		if waitFetchJobEmpty(job) {
			return true, nil, err
		}
		keep = true
		return false, observeFetchJob(job), err
	}
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return true, nil, err
	}
	command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	if err := command.Start(); err != nil {
		return true, nil, err
	}
	pid := uint32(command.Process.Pid)
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err == nil {
		err = windows.AssignProcessToJobObject(job, process)
		_ = windows.CloseHandle(process)
	}
	if err != nil {
		// The suspended process has not run or acquired any scratch path.
		_ = command.Process.Kill()
		_ = command.Wait()
		return true, nil, err
	}
	if err := resumeFetchMainThread(pid); err != nil {
		_ = windows.TerminateJobObject(job, 1)
		_ = command.Process.Kill()
		_ = command.Wait()
		return finish(err)
	}
	err = command.Wait()
	if fetchJobEmpty(job) {
		return true, nil, err
	}
	// WaitDelay may have closed our pipes or killed the direct process only.
	// Termination and the later count are both on the retained kernel handle.
	_ = windows.TerminateJobObject(job, 1)
	return finish(err)
}

// The exact kernel handle is the witness. Keep it until the job positively
// reports no writers, not merely until termination was requested.
func observeFetchJob(job windows.Handle) func() bool {
	type retainedJob struct {
		mu       sync.Mutex
		handle   windows.Handle
		disposed bool
	}
	retained := &retainedJob{handle: job}
	cleanup := runtime.AddCleanup(retained, func(handle windows.Handle) {
		_ = windows.CloseHandle(handle)
	}, job)
	return func() bool {
		defer runtime.KeepAlive(retained)
		retained.mu.Lock()
		defer retained.mu.Unlock()
		if retained.disposed {
			return true
		}
		if !fetchJobEmpty(retained.handle) {
			return false
		}
		cleanup.Stop()
		_ = windows.CloseHandle(retained.handle)
		retained.disposed = true
		return true
	}
}

var getFetchThreadOwner = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessIdOfThread")

func resumeFetchMainThread(pid uint32) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ThreadEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	err = windows.Thread32First(snapshot, &entry)
	var id uint32
	for err == nil {
		if entry.OwnerProcessID == pid {
			if id != 0 {
				return syscall.EINVAL
			}
			id = entry.ThreadID
		}
		entry.Size = uint32(unsafe.Sizeof(entry))
		err = windows.Thread32Next(snapshot, &entry)
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return err
	}
	if id == 0 {
		return syscall.EINVAL
	}
	thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME|windows.THREAD_QUERY_LIMITED_INFORMATION, false, id)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(thread)
	// A cancelled launch can lose its suspended thread before OpenThread;
	// verify the opened handle still refers to a thread in our process.
	owner, _, err := getFetchThreadOwner.Call(uintptr(thread))
	if owner == 0 {
		return err
	}
	if owner != uintptr(pid) {
		return syscall.EINVAL
	}
	if previous, err := windows.ResumeThread(thread); err != nil {
		return err
	} else if previous != 1 {
		return syscall.EINVAL
	}
	return nil
}

// JOBOBJECT_BASIC_ACCOUNTING_INFORMATION (winnt.h).
type fetchJobAccounting struct {
	totalUser, totalKernel, periodUser, periodKernel                      int64
	totalPageFaults, totalProcesses, activeProcesses, terminatedProcesses uint32
}

func fetchJobEmpty(job windows.Handle) bool {
	var accounting fetchJobAccounting
	return windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&accounting)), uint32(unsafe.Sizeof(accounting)), nil) == nil && accounting.activeProcesses == 0
}

func waitFetchJobEmpty(job windows.Handle) bool {
	deadline := time.Now().Add(50 * time.Millisecond)
	for {
		if fetchJobEmpty(job) {
			return true
		}
		if remaining := time.Until(deadline); remaining > 0 {
			time.Sleep(min(remaining, 5*time.Millisecond))
		} else {
			return false
		}
	}
}
