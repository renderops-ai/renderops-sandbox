package firecracker

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// jailWorker is a manager with the jail enabled over temp dirs (one filesystem).
func jailWorker(t *testing.T) *FireCrackerManager {
	t.Helper()
	root := t.TempDir()
	jailer := filepath.Join(root, "jailer")
	if err := os.WriteFile(jailer, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := NewFirecrackerManager(filepath.Join(root, "sockets"), root, "/opt/renderops/worker/assets/firecracker",
		&recordingDiskStore{}, 4, 1, 997, 988)
	f.writableDisks = &localDiskStore{root: root}
	if err := f.EnableJail(JailConfig{
		JailerPath: jailer,
		BaseDir:    filepath.Join(root, "jail"),
		AssetsDir:  filepath.Join(root, "jail-assets"),
		UIDBase:    100000,
	}, true); err != nil {
		t.Fatal(err)
	}
	return f
}

// localDiskStore roots writable disks in a temp dir for EnableJail's filesystem check.
type localDiskStore struct {
	recordingDiskStore
	root string
}

func (s *localDiskStore) Root() string { return s.root }

func TestEnableJailChecksItsSetup(t *testing.T) {
	root := t.TempDir()
	f := NewFirecrackerManager(root, root, "/fc", &recordingDiskStore{}, 1, 1, 0, 0)
	f.writableDisks = &localDiskStore{root: root}
	good := JailConfig{BaseDir: filepath.Join(root, "jail"), AssetsDir: filepath.Join(root, "assets"), UIDBase: 100000}

	missing := good
	missing.JailerPath = filepath.Join(root, "no-such-jailer")
	if err := f.EnableJail(missing, true); err == nil {
		t.Fatal("missing jailer accepted")
	}
	notExec := good
	notExec.JailerPath = filepath.Join(root, "jailer-noexec")
	os.WriteFile(notExec.JailerPath, []byte("x"), 0o644)
	if err := f.EnableJail(notExec, true); err == nil {
		t.Fatal("non-executable jailer accepted")
	}
	lowUID := good
	lowUID.JailerPath = filepath.Join(root, "jailer")
	os.WriteFile(lowUID.JailerPath, []byte("x"), 0o755)
	lowUID.UIDBase = 999
	if err := f.EnableJail(lowUID, true); err == nil {
		t.Fatal("uid base inside system users accepted")
	}
	if f.jailNewVMs() {
		t.Fatal("jail on after failed setup")
	}

	ok := lowUID
	ok.UIDBase = 100000
	if err := f.EnableJail(ok, false); err != nil {
		t.Fatal(err)
	}
	if f.jailNewVMs() || f.jailCfg == nil {
		t.Fatal("restore-only jail: new VMs must not be jailed, jailed snapshots must still restore")
	}
}

func TestJailedSnapshotsAreToldApartByTheirVsock(t *testing.T) {
	if !(&SnapshotTemplate{VsockPath: "/v.sock"}).jailed() {
		t.Fatal("jail snapshot not recognised")
	}
	if (&SnapshotTemplate{VsockPath: "/opt/renderops/worker/sockets/vsock-x.sock"}).jailed() {
		t.Fatal("pre-jail snapshot taken for a jailed one")
	}
}

func TestJailedSnapshotNeedsAJailConfiguredWorker(t *testing.T) {
	f := NewFirecrackerManager(t.TempDir(), "", "/fc", &recordingDiskStore{}, 1, 1, 0, 0)
	_, err := f.ResumeFromSnapshot(context.Background(), VMConfig{}, &SnapshotTemplate{SnapPath: "/p/snap", VsockPath: jailVsock})
	if err == nil || !strings.Contains(err.Error(), "jail") {
		t.Fatalf("err = %v", err)
	}
}

func TestPublishJailTemplateLeavesARootOwnedReadOnlyCopy(t *testing.T) {
	calls := recordChowns(t)
	f := jailWorker(t)
	disk := filepath.Join(f.writableDisks.Root(), "writable-build.ext4")
	os.WriteFile(disk, []byte("disk"), 0o600)
	vm := &MicroVM{ID: "build-vm", WritableDiskPath: disk}
	j, err := newVMJail(*f.jailCfg, vm.ID, f.jailCfg.jailUID(-1, 1), f.BinaryPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.prepare(); err != nil {
		t.Fatal(err)
	}
	vm.jail = j
	for in, body := range map[string]string{jailTmplSnap: "state", jailTmplMem: "memory"} {
		p, _ := j.hostPath(in)
		os.WriteFile(p, []byte(body), 0o600)
	}

	snap, mem, err := f.publishJailTemplate(vm)
	if err != nil {
		t.Fatal(err)
	}
	for p, body := range map[string]string{snap: "state", mem: "memory"} {
		if !strings.HasPrefix(p, f.jailCfg.AssetsDir) {
			t.Errorf("%s is outside the shared assets", p)
		}
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o444 {
			t.Errorf("%s mode = %v, want 0444", p, info.Mode().Perm())
		}
		if b, _ := os.ReadFile(p); string(b) != body {
			t.Errorf("%s = %q", p, b)
		}
		if !chownedTo(*calls, p, 0) {
			t.Errorf("%s not handed to root", p)
		}
	}
	if !chownedTo(*calls, disk, 0) {
		t.Error("build disk not handed back to root")
	}
}

func TestReleaseJailKeepsAPausedDiskAsRoots(t *testing.T) {
	calls := recordChowns(t)
	f := jailWorker(t)
	disk := filepath.Join(f.writableDisks.Root(), "writable-s.ext4")
	os.WriteFile(disk, []byte("state"), 0o600)
	j, _ := newVMJail(*f.jailCfg, "paused-vm", f.jailCfg.jailUID(2, 0), f.BinaryPath)
	j.prepare()
	j.linkOwned(disk, jailWritable)
	vm := &MicroVM{ID: "paused-vm", WritableDiskPath: disk, jail: j}

	f.releaseJail(vm, true)
	if _, err := os.Stat(j.dir()); !os.IsNotExist(err) {
		t.Fatal("jail left behind")
	}
	if b, err := os.ReadFile(disk); err != nil || string(b) != "state" {
		t.Fatalf("kept disk lost: %q %v", b, err)
	}
	if !chownedTo(*calls, disk, 0) {
		t.Fatal("kept disk not handed back to root")
	}
}

// fakeFirecracker answers the API calls a pause makes, writing snapshot files
// where Firecracker would: at the requested paths inside the VM's jail.
func fakeFirecracker(t *testing.T, j *vmJail, socket string) *[]map[string]string {
	t.Helper()
	requests := &[]map[string]string{}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/snapshot/create" {
			var req map[string]string
			json.NewDecoder(r.Body).Decode(&req)
			*requests = append(*requests, req)
			for _, k := range []string{"snapshot_path", "mem_file_path"} {
				p, err := j.hostPath(req[k])
				if err != nil {
					http.Error(w, err.Error(), 400)
					return
				}
				os.WriteFile(p, []byte(req["snapshot_type"]+":"+k), 0o600)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return requests
}

func TestJailedPauseWritesInsideTheJailAndLinksOut(t *testing.T) {
	calls := recordChowns(t)
	f := jailWorker(t)
	j, _ := newVMJail(*f.jailCfg, "running-vm", f.jailCfg.jailUID(1, 0), f.BinaryPath)
	if err := j.prepare(); err != nil {
		t.Fatal(err)
	}
	vm := &MicroVM{ID: "running-vm", jail: j, trackDirty: true}
	if err := f.pointSocketsIntoJail(vm, j); err != nil {
		t.Fatal(err)
	}
	// Unix socket paths are short: serve the API from a short temp path instead.
	vm.SocketPath = filepath.Join(os.TempDir(), "fc-jail-test.sock")
	os.Remove(vm.SocketPath)
	requests := fakeFirecracker(t, j, vm.SocketPath)
	f.Vms[vm.ID] = vm

	pauseDir := filepath.Join(f.writableDisks.Root(), "pause", "sess")
	os.MkdirAll(pauseDir, 0o700)
	snapPath, memPath := filepath.Join(pauseDir, "snap"), filepath.Join(pauseDir, "mem-1")
	if err := f.SnapshotMemory(context.Background(), vm.ID, snapPath, memPath); err != nil {
		t.Fatal(err)
	}

	// Firecracker was only ever given paths inside its jail.
	if len(*requests) != 1 || (*requests)[0]["snapshot_path"] != jailPauseSnap || (*requests)[0]["mem_file_path"] != jailPauseMem {
		t.Fatalf("snapshot requests = %+v", *requests)
	}
	for p, body := range map[string]string{snapPath: "Full:snapshot_path", memPath: "Full:mem_file_path"} {
		if b, err := os.ReadFile(p); err != nil || string(b) != body {
			t.Fatalf("%s = %q, %v", p, b, err)
		}
		if !chownedTo(*calls, p, 0) {
			t.Errorf("%s not handed to root", p)
		}
	}
	for _, in := range []string{jailPauseSnap, jailPauseMem} {
		if p, _ := j.hostPath(in); fileExists(p) {
			t.Errorf("%s left in the jail", in)
		}
	}
	if vm.MemBasePath != memPath {
		t.Fatalf("memory base = %q, want the new pause memory", vm.MemBasePath)
	}
}

func chownedTo(calls []chownCall, path string, uid int) bool {
	for _, c := range calls {
		if c.path == path && c.uid == uid && c.gid == uid {
			return true
		}
	}
	return false
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestIPInSwitchesOnlyTheNetworkNamespace(t *testing.T) {
	got := strings.Join(ipIn("fc-ns-7", "link", "set", "fc-tap-7", "name", "tap0").Args, " ")
	if want := "nsenter --net=/var/run/netns/fc-ns-7 -- ip link set fc-tap-7 name tap0"; got != want {
		t.Fatalf("ipIn = %q, want %q (not `ip netns exec` or `ip -n`: both copy every mount)", got, want)
	}
}

func TestTapOwnerReadsIPDetails(t *testing.T) {
	// `ip -n fc-ns-5 -d link show fc-tap-5` on a worker (iproute2 6.1).
	owned := `3: fc-tap-5: <NO-CARRIER,BROADCAST,MULTICAST,UP> mtu 1500 qdisc fq_codel state DOWN mode DEFAULT group default qlen 1000
    link/ether aa:6c:3e:a0:b2:df brd ff:ff:ff:ff:ff:ff promiscuity 0  allmulti 0 minmtu 68 maxmtu 65521
    tun type tap pi off vnet_hdr on persist on user 100005 group 100005 addrgenmode eui64 numtxqueues 1 numrxqueues 1`
	if got := tapOwner(owned); got != 100005 {
		t.Fatalf("tapOwner = %d, want 100005", got)
	}
	unowned := strings.Replace(owned, "user 100005 group 100005 ", "", 1)
	if got := tapOwner(unowned); got != -1 {
		t.Fatalf("tapOwner without an owner = %d, want -1 (\"group default\" is not an owner)", got)
	}
}

func TestEnsureTAPOwnerSkipsOnlyAConfirmedOwner(t *testing.T) {
	f := &FireCrackerManager{}
	const slot = 987654 // no such slot netns: any real check fails

	f.tapOwners.set(slot, 100007)
	if err := f.ensureTAPOwner(slot, 100007, 100007); err != nil {
		t.Fatalf("confirmed owner: want no check and no error, got %v", err)
	}

	// A different uid must really be checked; here that fails, and the slot is forgotten
	// so the next restore checks again rather than trusting the old owner.
	if err := f.ensureTAPOwner(slot, 100008, 100008); err == nil {
		t.Fatal("different owner: want the real check to run (and fail here)")
	}
	if _, ok := f.tapOwners.get(slot); ok {
		t.Fatal("a failed check must forget the slot")
	}
}
