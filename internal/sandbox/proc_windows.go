package sandbox

import (
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// sysProcAttr starts rungvx without a console window of its own.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}

// signalGroup ends rungvx. Windows has no SIGTERM for a process without a
// console, so both signals terminate it; the controller deregisters the runner.
func signalGroup(cmd *exec.Cmd, _ syscall.Signal) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

var (
	jobOnce sync.Once
	jobErr  error
)

// bindChildrenToController puts the controller in a Job Object that kills every
// member when its last handle closes. Children inherit the job, so no rungvx
// survives a crash or a forced service stop. rungvx then nests its own lockdown
// job inside this one.
func bindChildrenToController() error {
	jobOnce.Do(func() {
		job, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			jobErr = fmt.Errorf("create job object: %w", err)
			return
		}
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
			_ = windows.CloseHandle(job)
			jobErr = fmt.Errorf("set kill-on-close: %w", err)
			return
		}
		if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
			_ = windows.CloseHandle(job)
			jobErr = fmt.Errorf("assign controller to job: %w", err)
			return
		}
		// The handle stays open for the life of the process on purpose.
	})
	return jobErr
}
