//go:build !linux

package firecracker

import (
	"os"
	"os/exec"
)

// startInCgroup is Linux only; elsewhere the caller places the process afterwards.
func startInCgroup(*exec.Cmd, *os.File) bool { return false }
