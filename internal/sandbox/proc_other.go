//go:build unix && !linux

package sandbox

import (
	"os/exec"
	"syscall"
)

// sysProcAttr places rungvx in its own process group. Hosts other than Linux are
// supported for development only.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

func signalGroup(cmd *exec.Cmd, sig syscall.Signal) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, sig)
}

// bindChildrenToController is a no-op: launchd and the shell stop the process
// group of the controller.
func bindChildrenToController() error { return nil }
