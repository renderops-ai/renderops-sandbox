//go:build !linux

package firecracker

import "os/exec"

// waitProcess needs Linux pidfds to wait without a thread; elsewhere it is
// cmd.Wait.
func waitProcess(cmd *exec.Cmd) error { return cmd.Wait() }
