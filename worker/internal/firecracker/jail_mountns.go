package firecracker

// The mount namespace jailers start in. The jailer copies its parent's mount
// namespace (unshare) and walks the copy twice more (making it a slave, detaching
// the old root after pivot_root), all under the kernel's one global namespace lock.
// The worker's namespace holds one mount per network slot (/var/run/netns), so on
// a big host every jailed restore copies hundreds of mounts while every other
// restore waits for the lock. Jailed restores start instead in a private copy of
// the worker's namespace without /var/run/netns (about 30 mounts), taken once at
// startup. That copy sees no mount the worker makes later, which jails don't need:
// their files are hard links (see jail.go).

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"
)

// PrepareJailerMountNS sets up the mount namespace jailed restores start in. If it
// can't, they start in the worker's namespace, as before. Call at startup, after
// the network slots are provisioned and before any VM runs.
func (f *FireCrackerManager) PrepareJailerMountNS() {
	if f.jailCfg == nil {
		return
	}
	ns, mounts, err := openJailerMountNS(f.jailCfg.BaseDir)
	if err != nil {
		slog.Warn("jail: jailers start in the worker's mount namespace", "component", "worker", "err", err)
		return
	}
	f.jailerNS = ns
	f.jailerNSPath = fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), ns.Fd())
	slog.Info("jail: jailers start in a small mount namespace", "component", "worker", "mounts", mounts)
}

// openJailerMountNS makes the namespace and returns it open; the open file keeps it
// alive after the process that made it is gone. baseDir (the jails) must be the
// same directory inside it as in the worker's namespace.
func openJailerMountNS(baseDir string) (*os.File, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// unshare makes the copy private before the umount, so the worker's slots
	// never see it.
	holder := exec.CommandContext(ctx, "unshare", "--mount", "--propagation", "private", "--",
		"sh", "-c", "umount -l /var/run/netns && echo ready && exec sleep infinity")
	out, err := holder.StdoutPipe()
	if err != nil {
		return nil, 0, fmt.Errorf("namespace holder stdout: %w", err)
	}
	if err := holder.Start(); err != nil {
		return nil, 0, fmt.Errorf("start namespace holder: %w", err)
	}
	defer func() {
		// The holder is only needed until its namespace is open. Kill fails only
		// if it already exited, and Wait then reports how; neither matters here.
		_ = holder.Process.Kill()
		_ = holder.Wait()
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	if line != "ready\n" {
		return nil, 0, fmt.Errorf("namespace holder did not get ready (%q): %v", line, err)
	}
	proc := fmt.Sprintf("/proc/%d", holder.Process.Pid)
	want, err := os.Stat(baseDir)
	if err != nil {
		return nil, 0, fmt.Errorf("stat jail base: %w", err)
	}
	got, err := os.Stat(proc + "/root" + baseDir)
	if err != nil {
		return nil, 0, fmt.Errorf("stat jail base in the jailer namespace: %w", err)
	}
	if !os.SameFile(want, got) {
		return nil, 0, fmt.Errorf("jail base %s is not the same directory in the jailer namespace", baseDir)
	}
	info, err := os.ReadFile(proc + "/mountinfo")
	if err != nil {
		return nil, 0, fmt.Errorf("read jailer namespace mounts: %w", err)
	}
	ns, err := os.Open(proc + "/ns/mnt")
	if err != nil {
		return nil, 0, fmt.Errorf("open jailer namespace: %w", err)
	}
	return ns, strings.Count(string(info), "\n"), nil
}
