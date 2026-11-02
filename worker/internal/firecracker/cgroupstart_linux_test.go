package firecracker

import (
	"os"
	"os/exec"
	"testing"
)

// startInCgroup has the process born in the cgroup (clone3 CLONE_INTO_CGROUP).
func TestStartInCgroupSetsTheCgroupFD(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	cmd := exec.Command("true")
	if !startInCgroup(cmd, dir) {
		t.Fatal("Linux must start processes inside their cgroup")
	}
	if !cmd.SysProcAttr.UseCgroupFD || cmd.SysProcAttr.CgroupFD != int(dir.Fd()) {
		t.Fatalf("SysProcAttr = %+v", cmd.SysProcAttr)
	}
}
