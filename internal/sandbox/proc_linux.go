package sandbox

import (
	"os/exec"
	"syscall"
)

// sysProcAttr puts rungvx and its systrap stubs in their own process group and kills
// rungvx if the controller dies, so no sandbox outlives its controller.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}

func signalGroup(cmd *exec.Cmd, sig syscall.Signal) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, sig)
}

// bindChildrenToController is a no-op on Linux, where Pdeathsig already ends each
// sandbox with the controller.
func bindChildrenToController() error { return nil }
