package firecracker

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// sizeofIfreq is struct ifreq on 64-bit Linux: a 16-byte name and a 24-byte union.
const sizeofIfreq = 40

// renameLinkIn renames the network device from to to inside the network
// namespace /var/run/netns/<netns>, from this process: a socket opened in that
// namespace and one SIOCSIFNAME ioctl, the same kernel rename ip does over
// netlink.
func renameLinkIn(netns, from, to string) error {
	if len(from) >= unix.IFNAMSIZ || len(to) >= unix.IFNAMSIZ {
		return fmt.Errorf("rename %q to %q: names are limited to %d bytes", from, to, unix.IFNAMSIZ-1)
	}
	ns, err := os.Open(filepath.Join("/var/run/netns", netns))
	if err != nil {
		return fmt.Errorf("open netns %s: %w", netns, err)
	}
	defer ns.Close()
	// setns moves only the calling thread into the namespace. The goroutine keeps
	// its thread locked and exits, so Go discards that thread instead of running
	// other goroutines in the slot's namespace.
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		done <- renameOnThisThread(int(ns.Fd()), from, to)
	}()
	if err := <-done; err != nil {
		return fmt.Errorf("netns %s: %w", netns, err)
	}
	return nil
}

func renameOnThisThread(nsFD int, from, to string) error {
	if err := unix.Setns(nsFD, unix.CLONE_NEWNET); err != nil {
		return fmt.Errorf("enter: %w", err)
	}
	// A socket belongs to the namespace it was opened in; the ioctl renames there.
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("socket: %w", err)
	}
	defer func() {
		// Only used for the ioctl below: nothing to report if closing it fails.
		_ = unix.Close(fd)
	}()
	// struct ifreq: ifr_name, then ifr_newname at the start of the union.
	var req [sizeofIfreq]byte
	copy(req[:unix.IFNAMSIZ], from)
	copy(req[unix.IFNAMSIZ:2*unix.IFNAMSIZ], to)
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.SIOCSIFNAME, uintptr(unsafe.Pointer(&req[0]))); errno != 0 {
		return fmt.Errorf("rename %s to %s: %w", from, to, errno)
	}
	return nil
}
