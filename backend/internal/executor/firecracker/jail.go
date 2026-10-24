package firecracker

// Per-VM jail: with a JailConfig, each Firecracker is started by Firecracker's own
// jailer, inside a chroot that holds only that VM's files and as a uid of its own,
// so one VMM can neither see nor open another VM's disk, memory or sockets. Without
// a JailConfig (the default) VMs start exactly as before.
//
// Files get into a jail as hard links, never as mounts: jailed restores start in a
// copy of the worker's mount namespace taken at startup (jail_mountns.go), which
// sees no later mount, and otherwise the jailer's mount namespace is a slave of the
// host's, so unmounting a host-side bind mount would take it away from the jail
// too. Hard links need the jail, the per-VM files and the shared read-only copies
// on one filesystem.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// JailConfig turns the jailer on for every VM a manager starts.
type JailConfig struct {
	JailerPath string // the jailer from the same Firecracker release as the VMM
	BaseDir    string // chroot base (--chroot-base-dir); same filesystem as AssetsDir and the writable disks
	AssetsDir  string // root-owned read-only copies of shared files (kernel, initramfs, rootfs, template snapshots)
	UIDBase    int    // VMs run as uid = gid = UIDBase + n (see jailUID)
}

// Paths Firecracker is given inside its jail.
const (
	jailAPISocket = "/run/firecracker.socket"
	jailVsock     = "/v.sock"
)

// Cold-boot VMs (templates) have no slot; they take uids from this offset on, so
// they never share one with a slot VM.
const jailColdUIDOffset = 10000

// jailUID is the uid (and gid) a VM runs as: UIDBase+slot for slot VMs, so a slot's
// TAP can be owned by its uid ahead of time, and UIDBase+10000+n for cold boots.
func (c JailConfig) jailUID(slot int, coldIndex uint32) int {
	if slot >= 0 {
		return c.UIDBase + slot
	}
	return c.UIDBase + jailColdUIDOffset + int(coldIndex%jailColdUIDOffset)
}

// jailChown is os.Chown; tests replace it, since they don't run as root.
var jailChown = os.Chown

var jailIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// vmJail is one VM's jail.
type vmJail struct {
	cfg      JailConfig
	id       string
	uid      int
	execFile string // the Firecracker binary on the host
}

func newVMJail(cfg JailConfig, id string, uid int, execFile string) (*vmJail, error) {
	if !jailIDPattern.MatchString(id) {
		return nil, fmt.Errorf("jail id %q: want 1-64 letters, digits or dashes", id)
	}
	if uid <= 0 {
		return nil, fmt.Errorf("jail %s: uid %d must be positive", id, uid)
	}
	return &vmJail{cfg: cfg, id: id, uid: uid, execFile: execFile}, nil
}

// dir is the jailer's per-VM directory: <base>/<exec file name>/<id>.
func (j *vmJail) dir() string {
	return filepath.Join(j.cfg.BaseDir, filepath.Base(j.execFile), j.id)
}

// root is the VM's chroot.
func (j *vmJail) root() string { return filepath.Join(j.dir(), "root") }

// hostPath maps a path inside the jail to the same file on the host.
func (j *vmJail) hostPath(inJail string) (string, error) {
	if !filepath.IsAbs(inJail) || filepath.Clean(inJail) != inJail || inJail == "/" {
		return "", fmt.Errorf("jail path %q: want an absolute, clean file path", inJail)
	}
	return filepath.Join(j.root(), inJail), nil
}

// argv is the command that starts Firecracker in this jail, in netns when set.
func (j *vmJail) argv(netns string, firecrackerArgs ...string) []string {
	id := strconv.Itoa(j.uid)
	argv := []string{j.cfg.JailerPath,
		"--id", j.id,
		"--exec-file", j.execFile,
		"--uid", id,
		"--gid", id,
		"--chroot-base-dir", j.cfg.BaseDir,
	}
	if netns != "" {
		argv = append(argv, "--netns", filepath.Join("/var/run/netns", netns))
	}
	argv = append(argv, "--")
	return append(argv, firecrackerArgs...)
}

// argvIn is argv started by nsenter in mountNS, a mount namespace file (see
// jail_mountns.go); "" means the caller's namespace, and then it is just argv. The
// jailer would open its --netns path inside mountNS, which has no /var/run/netns,
// so nsenter joins netns instead: it opens both before entering either.
func (j *vmJail) argvIn(mountNS, netns string, firecrackerArgs ...string) []string {
	if mountNS == "" {
		return j.argv(netns, firecrackerArgs...)
	}
	argv := []string{"nsenter", "--mount=" + mountNS}
	if netns != "" {
		argv = append(argv, "--net="+filepath.Join("/var/run/netns", netns))
	}
	argv = append(argv, "--")
	return append(argv, j.argv("", firecrackerArgs...)...)
}

// prepare creates the chroot, owned by the VM's uid and closed to everyone else.
// The jailer fills in the rest (the Firecracker binary, /dev/kvm, /dev/net/tun).
func (j *vmJail) prepare() error {
	if err := os.MkdirAll(j.root(), 0o700); err != nil {
		return fmt.Errorf("create jail %s: %w", j.id, err)
	}
	if err := os.Chmod(j.dir(), 0o700); err != nil {
		return fmt.Errorf("lock jail %s: %w", j.id, err)
	}
	if err := os.Chmod(j.root(), 0o700); err != nil {
		return fmt.Errorf("lock jail root %s: %w", j.id, err)
	}
	if err := jailChown(j.root(), j.uid, j.uid); err != nil {
		return fmt.Errorf("give jail %s to uid %d: %w", j.id, j.uid, err)
	}
	return nil
}

// linkOwned puts one of this VM's own files (writable disk, pause snapshot) into
// the jail as a hard link and hands the file to the VM's uid, read-write for it only.
func (j *vmJail) linkOwned(hostFile, inJail string) error {
	dst, err := j.linkInto(hostFile, inJail)
	if err != nil {
		return err
	}
	if err := jailChown(dst, j.uid, j.uid); err != nil {
		return fmt.Errorf("give %s to uid %d: %w", inJail, j.uid, err)
	}
	return os.Chmod(dst, 0o600)
}

// linkShared puts a file every VM may read (kernel, initramfs, base rootfs, a
// template's snapshot) into the jail as a hard link to its read-only shared copy.
func (j *vmJail) linkShared(assets *sharedAssets, hostFile, inJail string) error {
	shared, err := assets.copyOf(hostFile)
	if err != nil {
		return err
	}
	_, err = j.linkInto(shared, inJail)
	return err
}

func (j *vmJail) linkInto(hostFile, inJail string) (string, error) {
	dst, err := j.hostPath(inJail)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", fmt.Errorf("create %s in jail %s: %w", filepath.Dir(inJail), j.id, err)
	}
	if err := jailChown(filepath.Dir(dst), j.uid, j.uid); err != nil {
		return "", fmt.Errorf("give %s to uid %d: %w", filepath.Dir(inJail), j.uid, err)
	}
	if err := os.Link(hostFile, dst); err != nil {
		if os.IsExist(err) {
			return dst, nil
		}
		return "", fmt.Errorf("link %s into jail %s as %s: %w", hostFile, j.id, inJail, err)
	}
	return dst, nil
}

// remove deletes the VM's jail. Every file in it is a hard link, so the files
// themselves (a kept disk, a pause snapshot, the shared copies) stay where they are.
func (j *vmJail) remove() error {
	dir := j.dir()
	base := filepath.Clean(j.cfg.BaseDir) + string(filepath.Separator)
	if !strings.HasPrefix(dir, base) {
		return fmt.Errorf("jail %s: %s is outside %s", j.id, dir, j.cfg.BaseDir)
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove jail %s: %w", j.id, err)
	}
	return nil
}

// sharedAssets keeps one root-owned, read-only copy of each shared file in
// AssetsDir, on the jails' filesystem so jails can hard-link it. A copy is keyed by
// the source's path, size and modification time, so a new asset version gets a new
// copy and VMs still running on the old one keep theirs.
type sharedAssets struct {
	dir string
	mu  sync.Mutex
}

func (a *sharedAssets) copyOf(src string) (string, error) {
	info, err := os.Stat(src)
	if err != nil {
		return "", fmt.Errorf("shared asset %s: %w", src, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("shared asset %s is not a regular file", src)
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%d", src, info.Size(), info.ModTime().UnixNano())))
	dst := filepath.Join(a.dir, hex.EncodeToString(sum[:8]), filepath.Base(src))

	a.mu.Lock()
	defer a.mu.Unlock()
	if _, err := os.Stat(dst); err == nil {
		return dst, nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", fmt.Errorf("create shared asset dir: %w", err)
	}
	tmp := dst + ".tmp"
	if err := copySparse(src, tmp); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("copy shared asset %s: %w", src, err)
	}
	if err := os.Chmod(tmp, 0o444); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("make shared asset read-only: %w", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("publish shared asset %s: %w", src, err)
	}
	return dst, nil
}

// copySparse copies src to dst, skipping zero blocks so sparse files (template
// memory, mostly-empty disk images) stay sparse.
func copySparse(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	const block = 1 << 20
	buf := make([]byte, block)
	zero := make([]byte, block)
	var off int64
	for {
		n, rerr := io.ReadFull(in, buf)
		if n > 0 {
			if !bytes.Equal(buf[:n], zero[:n]) {
				if _, err := out.WriteAt(buf[:n], off); err != nil {
					return err
				}
			}
			off += int64(n)
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if err := out.Truncate(info.Size()); err != nil {
		return err
	}
	return out.Sync()
}

// sameFilesystem reports whether two paths are on one filesystem, as hard links
// between the jails, the writable disks and the shared copies require.
func sameFilesystem(a, b string) (bool, error) {
	var sa, sb syscall.Stat_t
	if err := syscall.Stat(a, &sa); err != nil {
		return false, fmt.Errorf("stat %s: %w", a, err)
	}
	if err := syscall.Stat(b, &sb); err != nil {
		return false, fmt.Errorf("stat %s: %w", b, err)
	}
	return sa.Dev == sb.Dev, nil
}
