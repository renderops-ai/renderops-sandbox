package firecracker

// How the manager runs VMs in jails (see jail.go). EnableJail loads the jail
// config; with newVMs it also jails every VM it starts from then on: template
// builds, pool restores and session resumes. A snapshot taken in a jail records
// in-jail paths (its vsock is jailVsock), so it is always restored in a jail, even
// after jailing new VMs is switched off again. Snapshots taken outside a jail keep
// restoring exactly as before.

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/renderops-ai/renderops-sandbox/worker/internal/bootstrap"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/cgroup"

	"github.com/google/uuid"
)

// Files a jailed VM is given, inside its jail.
const (
	jailKernel    = "/vmlinux"
	jailInitrd    = "/initrd"
	jailRootfs    = "/rootfs.ext4"
	jailWritable  = "/writable.ext4"
	jailTmplSnap  = "/template.snap"
	jailTmplMem   = "/template.mem"
	jailPauseSnap = "/pause.snap"
	jailPauseMem  = "/pause.mem"
	jailPauseDiff = "/pause.diff"
)

// jailed reports whether the snapshot was taken in a jail.
func (t *SnapshotTemplate) jailed() bool { return t.VsockPath == jailVsock }

// EnableJail checks cfg and turns the jail on. newVMs jails every VM started from
// now on; without it only snapshots taken in a jail are restored in one.
func (f *FireCrackerManager) EnableJail(cfg JailConfig, newVMs bool) error {
	if info, err := os.Stat(cfg.JailerPath); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("jailer %s is not an executable file (%v)", cfg.JailerPath, err)
	}
	if cfg.UIDBase < 1000 {
		return fmt.Errorf("jail uid base %d overlaps system users", cfg.UIDBase)
	}
	for _, dir := range []string{cfg.BaseDir, cfg.AssetsDir} {
		if err := os.MkdirAll(dir, 0o711); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}
	// Hard links only work within one filesystem: jails, shared copies and the
	// writable disks (and pause snapshots next to them) must share it.
	for _, other := range []string{cfg.AssetsDir, f.writableDisks.Root()} {
		same, err := sameFilesystem(cfg.BaseDir, other)
		if err != nil {
			return err
		}
		if !same {
			return fmt.Errorf("jail base %s and %s are on different filesystems; jails need hard links", cfg.BaseDir, other)
		}
	}
	// EnableJail runs at startup, before any VM: every jail and jailed template
	// build left from a previous run is stale (paused sessions keep their own files).
	for _, stale := range []string{
		filepath.Join(cfg.BaseDir, filepath.Base(f.BinaryPath)),
		filepath.Join(cfg.AssetsDir, "templates"),
	} {
		if err := os.RemoveAll(stale); err != nil {
			return fmt.Errorf("clear stale jails in %s: %w", stale, err)
		}
	}
	clearStaleBuildNetns()
	f.jailCfg = &cfg
	f.jailAssets = &sharedAssets{dir: cfg.AssetsDir}
	f.jailNew = newVMs
	slog.Info("firecracker jail enabled", "jailer", cfg.JailerPath, "base", cfg.BaseDir, "uid_base", cfg.UIDBase, "new_vms", newVMs)
	return nil
}

func (f *FireCrackerManager) jailNewVMs() bool { return f.jailCfg != nil && f.jailNew }

// PrepareJailSlots hands every network slot's TAP to the jail user that slot's VMs
// run as, so the first jailed VM on a slot does not pay for recreating it (~30 ms on
// a user's create). Slots already owned are skipped, and owners survive worker
// restarts, so this costs only on a new or rebooted host. A slot that can't be
// prepared is left for the restore that uses it to retry. Call at startup, before
// any VM runs.
func (f *FireCrackerManager) PrepareJailSlots() {
	if !f.jailNewVMs() {
		return
	}
	start := time.Now()
	slots, failed := cap(f.slotPool.slots), 0
	for slot := 0; slot < slots; slot++ {
		uid := f.jailCfg.jailUID(slot, 0)
		if err := f.ensureTAPOwner(slot, uid, uid); err != nil {
			failed++
			slog.Warn("jail: slot TAP not prepared", "slot", slot, "err", err)
		}
	}
	slog.Info("jail: slot TAPs prepared", "slots", slots, "failed", failed, "ms", time.Since(start).Milliseconds())
}

// prepareColdJail builds the jail a cold-booted VM (a template build) runs in and
// points the VM's sockets at their places inside it.
func (f *FireCrackerManager) prepareColdJail(vm *MicroVM) (*vmJail, error) {
	uid := f.jailCfg.jailUID(-1, f.coldJailIdx.Add(1))
	j, err := newVMJail(*f.jailCfg, vm.ID, uid, f.BinaryPath)
	if err != nil {
		return nil, err
	}
	if err := j.prepare(); err != nil {
		return nil, err
	}
	links := []struct{ host, in string }{
		{vm.Config.KernelPath, jailKernel},
		{vm.Config.InitrdPath, jailInitrd},
		{vm.Config.RootfsPath, jailRootfs},
	}
	for _, l := range links {
		if err := j.linkShared(f.jailAssets, l.host, l.in); err != nil {
			j.remove()
			return nil, err
		}
	}
	if err := j.linkOwned(vm.WritableDiskPath, jailWritable); err != nil {
		j.remove()
		return nil, err
	}
	if err := f.pointSocketsIntoJail(vm, j); err != nil {
		j.remove()
		return nil, err
	}
	return j, nil
}

func (f *FireCrackerManager) pointSocketsIntoJail(vm *MicroVM, j *vmJail) error {
	api, err := j.hostPath(jailAPISocket)
	if err != nil {
		return err
	}
	vsock, err := j.hostPath(jailVsock)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(api), 0o700); err != nil {
		return fmt.Errorf("create socket dir in jail: %w", err)
	}
	if err := jailChown(filepath.Dir(api), j.uid, j.uid); err != nil {
		return fmt.Errorf("give socket dir to uid %d: %w", j.uid, err)
	}
	vm.SocketPath, vm.VsockPath = api, vsock
	return nil
}

// publishJailTemplate moves a jailed template build's snapshot out of its jail into
// the shared assets, root-owned and read-only, and hands the build's writable disk
// back to root: restores clone it and link the clone into their own jails.
func (f *FireCrackerManager) publishJailTemplate(vm *MicroVM) (snapPath, memPath string, err error) {
	dir := filepath.Join(f.jailCfg.AssetsDir, "templates", vm.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", fmt.Errorf("create template dir: %w", err)
	}
	out := map[string]string{jailTmplSnap: filepath.Join(dir, "template.snap"), jailTmplMem: filepath.Join(dir, "template.mem")}
	for in, dst := range out {
		src, err := vm.jail.hostPath(in)
		if err != nil {
			return "", "", err
		}
		if err := os.Link(src, dst); err != nil {
			return "", "", fmt.Errorf("publish %s: %w", in, err)
		}
		if err := jailChown(dst, 0, 0); err != nil {
			return "", "", fmt.Errorf("give %s to root: %w", dst, err)
		}
		if err := os.Chmod(dst, 0o444); err != nil {
			return "", "", fmt.Errorf("make %s read-only: %w", dst, err)
		}
	}
	if err := restAtRoot(vm.WritableDiskPath); err != nil {
		return "", "", err
	}
	return out[jailTmplSnap], out[jailTmplMem], nil
}

// restAtRoot hands a VM's file back to root, readable by root only, for when no
// VM is using it (a template's disk, a paused session's disk or snapshot).
func restAtRoot(path string) error {
	if path == "" {
		return nil
	}
	if err := jailChown(path, 0, 0); err != nil {
		return fmt.Errorf("give %s to root: %w", path, err)
	}
	return os.Chmod(path, 0o600)
}

// releaseJail removes a VM's jail on teardown. A kept disk goes back to root first.
func (f *FireCrackerManager) releaseJail(vm *MicroVM, keepDisk bool) {
	if keepDisk {
		if err := restAtRoot(vm.WritableDiskPath); err != nil {
			slog.Warn("jail: kept disk not handed back to root", "vm_id", vm.ID, "err", err)
		}
	}
	if err := vm.jail.remove(); err != nil {
		slog.Warn("jail: remove failed", "vm_id", vm.ID, "err", err)
	}
}

// tapOwnerCache remembers the uid each slot TAP was last made or found to belong
// to, so a restore doesn't start `ip` to check it every time. Only this worker
// changes slot TAPs while it runs: startup prepares them all, and a restore that
// fails forgets its slot so the next one checks again.
type tapOwnerCache struct {
	mu    sync.Mutex
	owner map[int]int
}

func (c *tapOwnerCache) get(slot int) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	uid, ok := c.owner[slot]
	return uid, ok
}

func (c *tapOwnerCache) set(slot, uid int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.owner == nil {
		c.owner = map[int]int{}
	}
	c.owner[slot] = uid
}

func (c *tapOwnerCache) forget(slot int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.owner, slot)
}

// ensureTAPOwner is ensureSlotTAPOwner, skipped when this worker already made or
// found uid the owner of the slot's TAP.
func (f *FireCrackerManager) ensureTAPOwner(slot, uid, gid int) error {
	if owner, ok := f.tapOwners.get(slot); ok && owner == uid {
		return nil
	}
	if err := ensureSlotTAPOwner(slot, uid, gid); err != nil {
		f.tapOwners.forget(slot)
		return err
	}
	f.tapOwners.set(slot, uid)
	return nil
}

// ensureSlotTAPOwner makes uid:gid the owner of a slot's TAP. Linux only lets a TAP's
// owner (in its group) attach to it, and both are fixed at creation, so a TAP owned by
// someone else is created again (it carries only its address; the slot's NAT
// matches the guest subnet, not the device). A no-op when uid already owns it.
func ensureSlotTAPOwner(slot, uid, gid int) error {
	ns := fmt.Sprintf("fc-ns-%d", slot)
	tap := bootstrap.SlotTAPName
	out, err := ipIn(ns, "-d", "link", "show", tap).Output()
	if err == nil && tapOwner(string(out)) == uid {
		return nil
	}
	steps := [][]string{
		{"link", "delete", tap},
		{"tuntap", "add", tap, "mode", "tap", "user", strconv.Itoa(uid), "group", strconv.Itoa(gid)},
		{"link", "set", tap, "address", bootstrap.SlotTAPMAC},
		{"addr", "add", slotTAPHostIP + "/30", "dev", tap},
		{"link", "set", tap, "up"},
	}
	for i, s := range steps {
		if out, err := ipIn(ns, s...).CombinedOutput(); err != nil && i > 0 {
			return fmt.Errorf("recreate %s in %s for uid %d (ip %s): %w: %s", tap, ns, uid, strings.Join(s, " "), err, out)
		}
	}
	return nil
}

// tapOwner returns the owner uid that `ip -d link show` prints for a TAP
// ("tun type tap ... user 100005 group 100005"), or -1 when it has none.
func tapOwner(ipDetails string) int {
	fields := strings.Fields(ipDetails)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == "user" {
			if uid, err := strconv.Atoi(fields[i+1]); err == nil {
				return uid
			}
		}
	}
	return -1
}

// slotTAPHostIP is the host side of every slot TAP (the guest's gateway).
const slotTAPHostIP = "172.16.0.1"

// loadSnapshotJailed restores a snapshot taken in a jail into a new jail. Every VM
// binds its vsock at its own jailVsock, so restores don't take restoreMu.
func (f *FireCrackerManager) loadSnapshotJailed(ctx context.Context, cfg VMConfig, tmpl *SnapshotTemplate, cloneDisk bool) (*MicroVM, error) {
	rt, err := f.runtimeFor(tmpl.FirecrackerVersion)
	if err != nil {
		return nil, err
	}
	t0 := time.Now()
	vmID := uuid.New().String()

	if err := f.acquireProvision(ctx); err != nil {
		return nil, fmt.Errorf("provision gate: %w", err)
	}
	defer f.releaseProvision()

	slot, err := f.slotPool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire network slot: %w", err)
	}
	nsName := fmt.Sprintf("fc-ns-%d", slot)
	tapSlotName := bootstrap.SlotTAPName
	// Snapshots taken before every slot's TAP had that name expect another one;
	// only those need the TAP renamed around the load.
	renameTap := tmpl.TapName != "" && tmpl.TapName != tapSlotName
	uid := f.jailCfg.jailUID(slot, 0)

	writableDiskPath := tmpl.WritableDiskPath
	var j *vmJail
	var cmd *exec.Cmd
	var cg *cgroup.Cgroup
	tapRenamed := false
	cleanup := func() {
		if cmd != nil && cmd.Process != nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
		if cg != nil {
			cg.Destroy()
		}
		if tapRenamed {
			if err := renameTAP(nsName, tmpl.TapName, tapSlotName); err != nil {
				slog.Warn("jail: TAP not renamed back after a failed restore", "component", "worker", "slot", slot, "err", err)
			}
		}
		if j != nil {
			j.remove()
		}
		if cloneDisk {
			_ = f.writableDisks.Delete(ctx, writableDiskPath)
		} else {
			_ = restAtRoot(writableDiskPath)
		}
		f.tapOwners.forget(slot) // let the next restore on this slot check the TAP again
		f.slotPool.Release(slot)
	}
	fail := func(format string, args ...any) (*MicroVM, error) {
		cleanup()
		return nil, fmt.Errorf(format, args...)
	}

	if cloneDisk {
		if writableDiskPath, err = f.writableDisks.Clone(ctx, vmID, tmpl.WritableDiskPath); err != nil {
			return fail("clone writable disk failed: %w", err)
		}
	}
	if j, err = newVMJail(f.jailConfigFor(rt), vmID, uid, rt.Binary); err != nil {
		return fail("%w", err)
	}
	if err := j.prepare(); err != nil {
		return fail("%w", err)
	}
	if err := j.linkShared(f.jailAssets, tmpl.RootfsPath, jailRootfs); err != nil {
		return fail("%w", err)
	}
	if err := j.linkOwned(writableDiskPath, jailWritable); err != nil {
		return fail("%w", err)
	}
	// A template's snapshot is shared and read-only; a paused session's is its own.
	snapIn, memIn := jailTmplSnap, jailTmplMem
	for _, l := range []struct{ host, in string }{{tmpl.SnapPath, snapIn}, {tmpl.MemPath, memIn}} {
		if cloneDisk {
			_, err = j.linkInto(l.host, l.in)
		} else {
			err = j.linkOwned(l.host, l.in)
		}
		if err != nil {
			return fail("%w", err)
		}
	}
	vm := &MicroVM{ID: vmID, FirecrackerVersion: rt.Version}
	if err := f.pointSocketsIntoJail(vm, j); err != nil {
		return fail("%w", err)
	}
	if err := f.ensureTAPOwner(slot, uid, uid); err != nil {
		return fail("%w", err)
	}

	var stdout, stderr bytes.Buffer
	argv := j.argvIn(f.jailerNSPath, nsName, "--api-sock", jailAPISocket)
	cmd = exec.Command(argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// The jailer starts inside the VM's cgroup and becomes Firecracker there.
	newCg, cgDir := newVMCgroup(cfg, vmID)
	if cg, err = startVMProcess(cmd, newCg, cgDir); err != nil {
		cmd = nil
		return fail("failed to start jailed firecracker: %w", err)
	}
	if err := waitForPath(ctx, vm.SocketPath, 5*time.Second); err != nil {
		return fail("jailed firecracker API socket: %w", err)
	}
	client := &http.Client{Transport: &http.Transport{DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
		return net.Dial("unix", vm.SocketPath)
	}}}

	if renameTap {
		if err := renameTAP(nsName, tapSlotName, tmpl.TapName); err != nil {
			return fail("TAP pre-rename failed in %s: %w", nsName, err)
		}
		tapRenamed = true
	}
	if err := f.putJSON(client, "http://localhost/snapshot/load", SnapshotLoadRequest{
		SnapshotPath:        snapIn,
		MemFilePath:         memIn,
		EnableDiffSnapshots: true,
		ResumeVM:            false,
	}); err != nil {
		return fail("snapshot load failed: %w", err)
	}
	for _, d := range []struct{ id, path string }{{"lower", jailRootfs}, {"writable", jailWritable}} {
		if err := f.patchJSON(client, "http://localhost/drives/"+d.id, map[string]string{"drive_id": d.id, "path_on_host": d.path}); err != nil {
			return fail("%s drive update failed: %w", d.id, err)
		}
	}
	if err := f.patchJSON(client, "http://localhost/vm", VMStateChange{State: "Resumed"}); err != nil {
		return fail("resume failed: %w", err)
	}
	if err := waitForPath(ctx, vm.VsockPath, 2*time.Second); err != nil {
		return fail("vsock did not become ready after resume: %w", err)
	}
	if renameTap {
		if err := renameTAP(nsName, tmpl.TapName, tapSlotName); err != nil {
			slog.Warn("jail: TAP not renamed back after restore", "component", "worker", "slot", slot, "err", err)
		}
		tapRenamed = false
	}

	vm.Config = cfg
	vm.Config.RootfsPath = tmpl.RootfsPath
	vm.State = VMStateRunning
	vm.WritableDiskPath = writableDiskPath
	vm.TapName = tapSlotName
	vm.Slot = slot
	vm.CreatedAt = time.Now()
	vm.Process = cmd
	vm.Stdout, vm.Stderr = &stdout, &stderr
	vm.SnapshotVsockPath = jailVsock
	vm.SnapshotTapName = tmpl.TapName
	vm.MemBasePath, vm.memBaseShared, vm.trackDirty = tmpl.MemPath, cloneDisk, true
	vm.jail = j
	vm.Cgroup = cg

	f.mu.Lock()
	f.Vms[vmID] = vm
	f.watch(vm)
	f.mu.Unlock()
	slog.Info("jailed snapshot restore", "vm_id", vmID, "slot", slot, "uid", uid, "total_ms", time.Since(t0).Milliseconds())
	return vm, nil
}

// snapshotMemoryJailed writes a paused jailed VM's snapshot inside its jail, then
// links it out to snapPath/memPath (same filesystem), at rest as root's. A VM with
// a known base memory writes only the changed pages and the worker builds memPath
// from them, as for an unjailed VM.
func (f *FireCrackerManager) snapshotMemoryJailed(client *http.Client, vm *MicroVM, snapPath, memPath string) error {
	j := vm.jail
	hostOf := func(in string) string { p, _ := j.hostPath(in); return p }
	for _, in := range []string{jailPauseSnap, jailPauseMem, jailPauseDiff} {
		os.Remove(hostOf(in))
	}
	defer func() {
		for _, in := range []string{jailPauseSnap, jailPauseMem, jailPauseDiff} {
			os.Remove(hostOf(in))
		}
	}()

	start := time.Now()
	written := false
	if vm.MemBasePath != "" {
		err := f.putJSON(client, "http://localhost/snapshot/create", SnapshotCreateRequest{
			SnapshotType: "Diff", SnapshotPath: jailPauseSnap, MemFilePath: jailPauseDiff,
		})
		if err == nil {
			var build memoryBuild
			if build, err = f.buildMemory(vm.MemBasePath, vm.memBaseShared, hostOf(jailPauseDiff), memPath); err == nil {
				written = true
				slog.Info("pause snapshot written", "vm_id", vm.ID, "type", "diff", "jailed", true,
					"changed_mb", build.changedBytes>>20, "base", build.clone, "ms", time.Since(start).Milliseconds())
			}
		}
		if err != nil {
			slog.Warn("jailed diff snapshot failed, writing a full one", "vm_id", vm.ID, "err", err)
			os.Remove(hostOf(jailPauseSnap))
		}
	}
	if !written {
		vm.MemBasePath = ""
		if err := f.putJSON(client, "http://localhost/snapshot/create", SnapshotCreateRequest{
			SnapshotType: "Full", SnapshotPath: jailPauseSnap, MemFilePath: jailPauseMem,
		}); err != nil {
			return fmt.Errorf("create full snapshot: %w", err)
		}
		if err := replaceLink(hostOf(jailPauseMem), memPath); err != nil {
			return err
		}
		slog.Info("pause snapshot written", "vm_id", vm.ID, "type", "full", "jailed", true, "ms", time.Since(start).Milliseconds())
	}
	if err := replaceLink(hostOf(jailPauseSnap), snapPath); err != nil {
		return err
	}
	for _, p := range []string{snapPath, memPath} {
		if err := restAtRoot(p); err != nil {
			return err
		}
	}
	if vm.trackDirty {
		vm.MemBasePath, vm.memBaseShared = memPath, false
	}
	return nil
}

// replaceLink makes dst a hard link to src, replacing any dst.
func replaceLink(src, dst string) error {
	os.Remove(dst)
	if err := os.Link(src, dst); err != nil {
		return fmt.Errorf("link %s to %s: %w", src, dst, err)
	}
	return nil
}
