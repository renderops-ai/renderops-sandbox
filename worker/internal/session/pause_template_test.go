package session

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/shared/sandboximage"
	"github.com/renderops-ai/renderops-sandbox/shared/vmsize"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/checkpoint"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/firecracker"
)

// oneTemplateImages serve a single template, at key.
type oneTemplateImages struct {
	key  string
	tmpl *firecracker.SnapshotTemplate
}

func (o oneTemplateImages) Pool(string) *firecracker.VMPool { return nil }
func (o oneTemplateImages) Template(key string) *firecracker.SnapshotTemplate {
	if key == o.key {
		return o.tmpl
	}
	return nil
}
func (o oneTemplateImages) DefaultTemplate() *firecracker.SnapshotTemplate { return nil }
func (o oneTemplateImages) Pools() []*firecracker.VMPool                   { return nil }
func (o oneTemplateImages) TemplateDisks() []string                        { return nil }

// A VM that booted cold has no template and no recorded restore paths, so it
// can't be paused; the refusal leaves the session as it was.
func TestPauseOfAColdBootedVMIsRefused(t *testing.T) {
	m, sess, _ := newLostTestManager(t, writeMemoryEvents(t, "0"))
	m.images = defaultOnlyImages{} // no templates at all
	var touched []string
	m.AddSlotRevoker(func(id string) { touched = append(touched, "slot grants revoked") })
	m.SetLogCollector(func(string, string) {}, func(string) { touched = append(touched, "logs stopped") })

	err := m.Pause(context.Background(), sess.ID)
	if err == nil || !strings.Contains(err.Error(), "cold-boot mode") {
		t.Fatalf("pause error = %v, want the cold-boot refusal", err)
	}
	if sess.State != StateActive || len(touched) != 0 {
		t.Fatalf("refused pause changed the session: state %s, %v", sess.State, touched)
	}
}

// A VM restored from a snapshot pauses with the device paths recorded on it,
// templates or not.
func TestPauseUsesTheVMsRecordedRestorePaths(t *testing.T) {
	m, sess, _ := newLostTestManager(t, writeMemoryEvents(t, "0"))
	m.waitExited = func(*firecracker.MicroVM) (firecracker.ExitInfo, bool) { return firecracker.ExitInfo{}, false }
	m.images = defaultOnlyImages{} // no templates at all
	sess.VM.SnapshotVsockPath, sess.VM.SnapshotTapName = "/restored/vsock.sock", "tap0"

	err := m.Pause(context.Background(), sess.ID)
	if err != nil && strings.Contains(err.Error(), "cold-boot mode") {
		t.Fatalf("pause refused a VM restored from a snapshot: %v", err)
	}
	if sess.VsockPathAtPause != "/restored/vsock.sock" || sess.TapNameAtPause != "tap0" {
		t.Fatalf("restore paths = %q, %q; want the VM's recorded ones", sess.VsockPathAtPause, sess.TapNameAtPause)
	}
}

// Without recorded paths, the sandbox's own size template comes before the
// default image's.
type twoTemplateImages struct {
	oneTemplateImages
	defaultTemplate *firecracker.SnapshotTemplate
}

func (t twoTemplateImages) DefaultTemplate() *firecracker.SnapshotTemplate { return t.defaultTemplate }

func TestPausePrefersTheSizeTemplateToTheDefault(t *testing.T) {
	m, sess, _ := newLostTestManager(t, writeMemoryEvents(t, "0"))
	m.waitExited = func(*firecracker.MicroVM) (firecracker.ExitInfo, bool) { return firecracker.ExitInfo{}, false }
	nano := vmsize.Default()
	sess.Image, sess.VCPUs, sess.MemoryMB, sess.DiskGB = "debian", nano.VCPUs, nano.MemoryMB, nano.DiskGB
	m.images = twoTemplateImages{
		oneTemplateImages: oneTemplateImages{
			key:  sandboximage.PoolKey("debian", nano.Key()),
			tmpl: &firecracker.SnapshotTemplate{VsockPath: "/debian/vsock.sock", TapName: "tap-debian"},
		},
		defaultTemplate: &firecracker.SnapshotTemplate{VsockPath: "/alpine/vsock.sock", TapName: "tap-alpine"},
	}

	_ = m.Pause(context.Background(), sess.ID) // the snapshot itself fails: no Firecracker here
	if sess.VsockPathAtPause != "/debian/vsock.sock" || sess.TapNameAtPause != "tap-debian" {
		t.Fatalf("restore paths = %q, %q; want the debian size template's", sess.VsockPathAtPause, sess.TapNameAtPause)
	}
}

// Pausing needs only the sandbox's own template: with the default image's
// template missing, a sandbox of another image still pauses (and restores
// against its own template's device paths).
func TestPauseNeedsOnlyTheSandboxsOwnTemplate(t *testing.T) {
	m, sess, _ := newLostTestManager(t, writeMemoryEvents(t, "0"))
	m.waitExited = func(*firecracker.MicroVM) (firecracker.ExitInfo, bool) { return firecracker.ExitInfo{}, false }
	nano := vmsize.Default()
	sess.Image, sess.VCPUs, sess.MemoryMB, sess.DiskGB = "debian", nano.VCPUs, nano.MemoryMB, nano.DiskGB
	m.images = oneTemplateImages{
		key:  sandboximage.PoolKey("debian", nano.Key()),
		tmpl: &firecracker.SnapshotTemplate{VsockPath: "/debian/vsock.sock", TapName: "tap0"},
	}

	// This test VM has no Firecracker behind it, so the snapshot itself
	// fails; what matters is that the pause got past the template check.
	err := m.Pause(context.Background(), sess.ID)
	if err != nil && strings.Contains(err.Error(), "cold-boot mode") {
		t.Fatalf("pause refused although the sandbox has its own template: %v", err)
	}
	if sess.VsockPathAtPause != "/debian/vsock.sock" || sess.TapNameAtPause != "tap0" {
		t.Fatalf("restore paths = %q, %q; want the sandbox's own template's", sess.VsockPathAtPause, sess.TapNameAtPause)
	}
}

func (oneTemplateImages) RootfsRef(image, _ string) checkpoint.ImageRef {
	return checkpoint.ImageRef{Name: image}
}

func (oneTemplateImages) EnsureRootfs(context.Context, checkpoint.ImageRef) (string, error) {
	return "", errors.New("no rootfs in this test")
}
