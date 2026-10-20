package firecracker

import (
	"os"
	"os/exec"
	"syscall"
)

// startInCgroup makes cmd start inside the cgroup whose directory is dir
// (clone3 CLONE_INTO_CGROUP, Linux 5.7+), so the process never has to be moved.
func startInCgroup(cmd *exec.Cmd, dir *os.File) bool {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.UseCgroupFD = true
	cmd.SysProcAttr.CgroupFD = int(dir.Fd())
	return true
}
