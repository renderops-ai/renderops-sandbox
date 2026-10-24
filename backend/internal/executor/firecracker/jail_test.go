package firecracker

import (
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
)

type chownCall struct {
	path     string
	uid, gid int
}

// recordChowns replaces jailChown (tests don't run as root) and returns the calls.
func recordChowns(t *testing.T) *[]chownCall {
	t.Helper()
	calls := &[]chownCall{}
	prev := jailChown
	jailChown = func(path string, uid, gid int) error {
		*calls = append(*calls, chownCall{path, uid, gid})
		return nil
	}
	t.Cleanup(func() { jailChown = prev })
	return calls
}

func testJail(t *testing.T) (*vmJail, JailConfig) {
	t.Helper()
	base := t.TempDir()
	cfg := JailConfig{
		JailerPath: "/opt/renderops/worker/assets/jailer",
		BaseDir:    filepath.Join(base, "jail"),
		AssetsDir:  filepath.Join(base, "jail-assets"),
		UIDBase:    100000,
	}
	j, err := newVMJail(cfg, "6d1a884c-da26-4a57-9944-8b72d6652eb7", cfg.jailUID(12, 0), "/opt/renderops/worker/assets/firecracker")
	if err != nil {
		t.Fatal(err)
	}
	return j, cfg
}

func TestJailUIDs(t *testing.T) {
	cfg := JailConfig{UIDBase: 100000}
	if got := cfg.jailUID(0, 0); got != 100000 {
		t.Fatalf("slot 0 uid = %d", got)
	}
	if got := cfg.jailUID(37, 5); got != 100037 {
		t.Fatalf("slot 37 uid = %d", got)
	}
	// Cold boots never collide with slot uids.
	if got := cfg.jailUID(-1, 3); got != 110003 {
		t.Fatalf("cold boot uid = %d", got)
	}
	if got := cfg.jailUID(-1, jailColdUIDOffset+3); got != 110003 {
		t.Fatalf("cold boot uid wraps to %d", got)
	}
}

func TestJailRejectsBadIDsAndUIDs(t *testing.T) {
	cfg := JailConfig{BaseDir: "/jail", UIDBase: 100000}
	for _, id := range []string{"", "../etc", "a/b", "x y", string(make([]byte, 65))} {
		if _, err := newVMJail(cfg, id, 100001, "/fc"); err == nil {
			t.Errorf("id %q accepted", id)
		}
	}
	if _, err := newVMJail(cfg, "vm-1", 0, "/fc"); err == nil {
		t.Error("uid 0 accepted")
	}
}

func TestJailArgv(t *testing.T) {
	j, cfg := testJail(t)
	got := j.argv("fc-ns-12", "--api-sock", jailAPISocket)
	want := []string{cfg.JailerPath,
		"--id", "6d1a884c-da26-4a57-9944-8b72d6652eb7",
		"--exec-file", "/opt/renderops/worker/assets/firecracker",
		"--uid", "100012", "--gid", "100012",
		"--chroot-base-dir", cfg.BaseDir,
		"--netns", "/var/run/netns/fc-ns-12",
		"--", "--api-sock", "/run/firecracker.socket",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("argv =\n%q\nwant\n%q", got, want)
	}
	// Cold boots run in the host netns: no --netns.
	for _, a := range j.argv("", "--api-sock", jailAPISocket) {
		if a == "--netns" {
			t.Fatal("--netns without a netns")
		}
	}
}

func TestJailArgvInMountNS(t *testing.T) {
	j, _ := testJail(t)
	// nsenter joins both namespaces; the jailer gets no --netns, which it would
	// open inside the mount namespace.
	got := j.argvIn("/proc/7/fd/9", "fc-ns-12", "--api-sock", jailAPISocket)
	want := append([]string{"nsenter", "--mount=/proc/7/fd/9", "--net=/var/run/netns/fc-ns-12", "--"},
		j.argv("", "--api-sock", jailAPISocket)...)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("argvIn =\n%q\nwant\n%q", got, want)
	}
	// Without a mount namespace it is argv.
	got = j.argvIn("", "fc-ns-12", "--api-sock", jailAPISocket)
	if want := j.argv("fc-ns-12", "--api-sock", jailAPISocket); !reflect.DeepEqual(got, want) {
		t.Fatalf("argvIn without a mount namespace =\n%q\nwant\n%q", got, want)
	}
}

func TestJailPaths(t *testing.T) {
	j, cfg := testJail(t)
	wantRoot := filepath.Join(cfg.BaseDir, "firecracker", j.id, "root")
	if j.root() != wantRoot {
		t.Fatalf("root = %s, want %s", j.root(), wantRoot)
	}
	got, err := j.hostPath(jailVsock)
	if err != nil || got != filepath.Join(wantRoot, "v.sock") {
		t.Fatalf("hostPath(/v.sock) = %s, %v", got, err)
	}
	for _, bad := range []string{"v.sock", "/a/../../etc/passwd", "/", "/a//b"} {
		if _, err := j.hostPath(bad); err == nil {
			t.Errorf("hostPath(%q) accepted", bad)
		}
	}
}

func TestJailPrepareLocksTheRootToTheVMsUID(t *testing.T) {
	calls := recordChowns(t)
	j, _ := testJail(t)
	if err := j.prepare(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{j.dir(), j.root()} {
		info, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Errorf("%s mode = %v, want 0700", d, info.Mode().Perm())
		}
	}
	if len(*calls) != 1 || (*calls)[0] != (chownCall{j.root(), j.uid, j.uid}) {
		t.Fatalf("chowns = %+v", *calls)
	}
}

func TestJailLinkOwnedHardLinksAndHandsTheFileToTheVM(t *testing.T) {
	calls := recordChowns(t)
	j, _ := testJail(t)
	if err := j.prepare(); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(t.TempDir(), "writable-x.ext4")
	if err := os.WriteFile(disk, []byte("disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := j.linkOwned(disk, "/writable.ext4"); err != nil {
		t.Fatal(err)
	}
	inJail, _ := j.hostPath("/writable.ext4")
	if !sameInode(t, disk, inJail) {
		t.Fatal("not a hard link")
	}
	last := (*calls)[len(*calls)-1]
	if last != (chownCall{inJail, j.uid, j.uid}) {
		t.Fatalf("last chown = %+v", last)
	}
	if info, _ := os.Stat(inJail); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", info.Mode().Perm())
	}
	// Linking again (a retry) is fine.
	if err := j.linkOwned(disk, "/writable.ext4"); err != nil {
		t.Fatal(err)
	}
}

func TestJailSharedAssetsAreOneReadOnlyCopyForAllJails(t *testing.T) {
	recordChowns(t)
	j1, cfg := testJail(t)
	j2, err := newVMJail(cfg, "second-vm", cfg.jailUID(13, 0), j1.execFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range []*vmJail{j1, j2} {
		if err := j.prepare(); err != nil {
			t.Fatal(err)
		}
	}
	kernel := filepath.Join(t.TempDir(), "vmlinux")
	if err := os.WriteFile(kernel, []byte("kernel image"), 0o644); err != nil {
		t.Fatal(err)
	}
	assets := &sharedAssets{dir: cfg.AssetsDir}
	for _, j := range []*vmJail{j1, j2} {
		if err := j.linkShared(assets, kernel, "/vmlinux"); err != nil {
			t.Fatal(err)
		}
	}
	p1, _ := j1.hostPath("/vmlinux")
	p2, _ := j2.hostPath("/vmlinux")
	if !sameInode(t, p1, p2) {
		t.Fatal("jails got separate copies")
	}
	if sameInode(t, p1, kernel) {
		t.Fatal("jail linked the original, not the read-only copy")
	}
	info, _ := os.Stat(p1)
	if info.Mode().Perm() != 0o444 {
		t.Fatalf("shared copy mode = %v, want 0444", info.Mode().Perm())
	}
	if b, _ := os.ReadFile(p1); string(b) != "kernel image" {
		t.Fatalf("shared copy = %q", b)
	}
}

func TestJailSharedAssetsCopyANewVersion(t *testing.T) {
	assets := &sharedAssets{dir: t.TempDir()}
	src := filepath.Join(t.TempDir(), "rootfs.ext4")
	if err := os.WriteFile(src, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	c1, err := assets.copyOf(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("v2-longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	c2, err := assets.copyOf(src)
	if err != nil {
		t.Fatal(err)
	}
	if c1 == c2 {
		t.Fatal("a changed asset reused the old copy")
	}
	if b, _ := os.ReadFile(c1); string(b) != "v1" {
		t.Fatalf("old copy changed: %q", b)
	}
}

func TestJailSparseCopyKeepsContentAndSize(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "mem")
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("head"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("tail"), 5<<20); err != nil { // a hole in between
		t.Fatal(err)
	}
	f.Close()
	dst := filepath.Join(dir, "mem.copy")
	if err := copySparse(src, dst); err != nil {
		t.Fatal(err)
	}
	a, _ := os.ReadFile(src)
	b, _ := os.ReadFile(dst)
	if string(a) != string(b) {
		t.Fatal("copy differs")
	}
}

func TestJailRemoveDeletesOnlyTheJail(t *testing.T) {
	recordChowns(t)
	j, cfg := testJail(t)
	if err := j.prepare(); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(t.TempDir(), "writable-x.ext4")
	if err := os.WriteFile(disk, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := j.linkOwned(disk, "/writable.ext4"); err != nil {
		t.Fatal(err)
	}
	other, _ := newVMJail(cfg, "neighbour", cfg.jailUID(3, 0), j.execFile)
	if err := other.prepare(); err != nil {
		t.Fatal(err)
	}
	if err := j.remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(j.dir()); !os.IsNotExist(err) {
		t.Fatalf("jail still there: %v", err)
	}
	if b, err := os.ReadFile(disk); err != nil || string(b) != "keep me" {
		t.Fatalf("the VM's disk went with the jail: %q, %v", b, err)
	}
	if _, err := os.Stat(other.dir()); err != nil {
		t.Fatalf("neighbour's jail removed: %v", err)
	}
}

func sameInode(t *testing.T, a, b string) bool {
	t.Helper()
	var sa, sb syscall.Stat_t
	if err := syscall.Stat(a, &sa); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Stat(b, &sb); err != nil {
		t.Fatal(err)
	}
	return sa.Dev == sb.Dev && sa.Ino == sb.Ino
}
