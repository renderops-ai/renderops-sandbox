package firecracker

import (
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"
)

// threadsWaitingOnChildren counts this process's threads blocked in the kernel
// waiting for a child to exit (wait channel do_wait), and all its threads.
func threadsWaitingOnChildren(t *testing.T) (waiting, total int) {
	t.Helper()
	tasks, err := os.ReadDir("/proc/self/task")
	if err != nil {
		t.Fatalf("read /proc/self/task: %v", err)
	}
	for _, task := range tasks {
		wchan, err := os.ReadFile("/proc/self/task/" + task.Name() + "/wchan")
		if err == nil && string(wchan) == "do_wait" {
			waiting++
		}
	}
	return waiting, len(tasks)
}

// A worker waits on every running VM; a blocking cmd.Wait held one thread per
// VM (1,500 VMs, 1,500 threads in do_wait) until the worker hit its thread
// limits. Waiting on many processes must not park a thread on each. (The total
// can still rise a little: goroutines entering short system calls at once get
// spare threads, which then idle; those do not grow with the processes.)
func TestWaitProcessHoldsNoThreadWhileWaiting(t *testing.T) {
	const processes = 200
	cmds := make([]*exec.Cmd, processes)
	for i := range cmds {
		cmds[i] = exec.Command("sleep", "2")
		if err := cmds[i].Start(); err != nil {
			t.Fatalf("start sleep: %v", err)
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, processes)
	for _, cmd := range cmds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- waitProcess(cmd)
		}()
	}
	time.Sleep(500 * time.Millisecond) // every waiter is parked, none has exited
	waiting, total := threadsWaitingOnChildren(t)
	wg.Wait()
	close(errs)

	t.Logf("waiting on %d processes: %d threads in do_wait, %d threads in all", processes, waiting, total)
	if waiting > 0 {
		t.Fatalf("%d threads are blocked waiting on children; waits must not hold a thread each", waiting)
	}
	for err := range errs {
		if err != nil {
			t.Fatalf("sleep 2 should exit cleanly: %v", err)
		}
	}
}

func TestWaitProcessReportsHowTheProcessEnded(t *testing.T) {
	exited := exec.Command("sh", "-c", "exit 3")
	if err := exited.Start(); err != nil {
		t.Fatal(err)
	}
	info := exitInfoFrom(exited.ProcessState, waitProcess(exited))
	if info.ExitCode != 3 || info.Signaled || info.WaitErr != "" {
		t.Fatalf("exit 3: got %+v", info)
	}

	killed := exec.Command("sleep", "30")
	if err := killed.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- waitProcess(killed) }()
	time.Sleep(100 * time.Millisecond)
	if err := killed.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		info := exitInfoFrom(killed.ProcessState, err)
		if !info.Signaled || info.Status != "signal: killed" || info.WaitErr != "" {
			t.Fatalf("killed: got %+v", info)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waitProcess did not return after the process was killed")
	}

	// A process that already exited (a zombie) is reaped at once.
	quick := exec.Command("true")
	if err := quick.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := waitProcess(quick); err != nil {
		t.Fatalf("true: %v", err)
	}
}
