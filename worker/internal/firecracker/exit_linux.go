package firecracker

import (
	"os"
	"os/exec"

	"golang.org/x/sys/unix"
)

// waitProcess waits for cmd's process to exit without holding an OS thread,
// then reaps it with cmd.Wait.
//
// cmd.Wait blocks its thread in the kernel (waitid) until the process exits,
// and every running VM has a watcher, so a worker held one idle thread per VM:
// 1,500 VMs, 1,500 threads in do_wait. That ran into systemd's TasksMax for
// the worker (8,192) and Go's 10,000-thread limit, which kills the process,
// well before CPU or memory ran out. A pidfd becomes readable when its process
// exits, and Go's network poller waits on it like a socket, with no thread.
func waitProcess(cmd *exec.Cmd) error {
	if cmd.Process != nil {
		awaitExit(cmd.Process.Pid)
	}
	return cmd.Wait()
}

// awaitExit returns once the process has exited (it is not reaped), or at
// once if it cannot wait through a pidfd; cmd.Wait then blocks as before.
func awaitExit(pid int) {
	pidfd, err := unix.PidfdOpen(pid, unix.PIDFD_NONBLOCK)
	if err != nil {
		return // already gone (cmd.Wait reaps it) or no pidfd support
	}
	// A non-blocking fd given to os.NewFile is registered with the poller.
	pf := os.NewFile(uintptr(pidfd), "pidfd")
	defer pf.Close()
	rc, err := pf.SyscallConn()
	if err != nil {
		return
	}
	// Read calls the func, and while it returns false parks the goroutine
	// until the poller reports the pidfd readable, i.e. the process exited.
	_ = rc.Read(func(fd uintptr) bool {
		ready := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, err := unix.Poll(ready, 0)
		return err != nil || n > 0
	})
}
