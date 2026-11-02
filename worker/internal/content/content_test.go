package content

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/shared/sandboximage"
	"github.com/renderops-ai/renderops-sandbox/shared/vmsize"
	workerconfig "github.com/renderops-ai/renderops-sandbox/worker/internal/config"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/firecracker"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/template"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/writabledisk"
)

func testVMManager(t *testing.T) *firecracker.FireCrackerManager {
	t.Helper()
	disks, err := writabledisk.NewFilesystem(t.TempDir(), writabledisk.CloneAuto)
	if err != nil {
		t.Fatal(err)
	}
	return firecracker.NewFirecrackerManager(t.TempDir(), t.TempDir(), "/bin/true", disks, 4, 4, 0, 0)
}

func shutdown(t *testing.T, images *Images) {
	t.Cleanup(func() {
		for _, pool := range images.Pools() {
			pool.Shutdown()
		}
	})
}

// The default image keeps its template directories: the default size at the
// snapshot dir's root (in RAM), the other sizes in a directory each.
func TestDefaultImageTemplateDirs(t *testing.T) {
	cfg := &workerconfig.Config{SnapshotDir: "/dev/shm/fc-snapshots"}
	img := defaultImage(cfg, firecracker.VMConfig{RootfsPath: "/assets/rootfs/rootfs-alpine.ext4"})
	if img.name != sandboximage.Default || !img.coldBoot || !reflect.DeepEqual(img.sizes, vmsize.Sizes) {
		t.Fatalf("default image = %+v", img)
	}
	for size, want := range map[string]string{"nano": "/dev/shm/fc-snapshots", "small": "/dev/shm/fc-snapshots/small", "medium": "/dev/shm/fc-snapshots/medium"} {
		sz, err := vmsize.ByName(size)
		if err != nil {
			t.Fatal(err)
		}
		if got := img.snapshotDir(sz); got != want {
			t.Errorf("%s template dir = %q, want %q", size, got, want)
		}
	}
}

// Every size of the default image gets a pool, booting cold where its template
// is missing; a pinned image gets pools only where it has a template.
func TestPoolsFollowTemplates(t *testing.T) {
	vmManager := testVMManager(t)
	images := &Images{pools: map[string]*firecracker.VMPool{}, templates: map[string]*firecracker.SnapshotTemplate{}}
	shutdown(t, images)

	nano, small, medium := vmsize.Sizes[0], vmsize.Sizes[1], vmsize.Sizes[2]
	def := image{name: sandboximage.Default, sizes: vmsize.Sizes, coldBoot: true}
	defNano := &firecracker.SnapshotTemplate{RootfsPath: "/alpine.ext4", WritableDiskPath: "/disks/writable-alpine-nano.ext4"}
	images.add(def, map[string]*firecracker.SnapshotTemplate{nano.Key(): defNano}, vmManager, 4)

	pinned := image{name: "debian", sizes: []vmsize.Size{nano, small, medium}}
	debianSmall := &firecracker.SnapshotTemplate{RootfsPath: "/debian.ext4", WritableDiskPath: "/disks/writable-debian-small.ext4"}
	images.add(pinned, map[string]*firecracker.SnapshotTemplate{small.Key(): debianSmall}, vmManager, 4)

	for _, sz := range vmsize.Sizes {
		if images.Pool(sandboximage.PoolKey(sandboximage.Default, sz.Key())) == nil {
			t.Errorf("default image has no pool at %s", sz.Name)
		}
	}
	if images.Template(sandboximage.PoolKey(sandboximage.Default, small.Key())) != nil {
		t.Error("a cold-boot size has a template")
	}
	if images.Pool(sandboximage.PoolKey("debian", small.Key())) == nil {
		t.Error("debian has no pool at its templated size")
	}
	for _, sz := range []vmsize.Size{nano, medium} {
		if images.Pool(sandboximage.PoolKey("debian", sz.Key())) != nil {
			t.Errorf("debian has a pool at %s without a template", sz.Name)
		}
	}
	if images.DefaultTemplate() != defNano {
		t.Error("default template is not the default image's at the default size")
	}
	if got := len(images.Pools()); got != len(vmsize.Sizes)+1 {
		t.Errorf("pools = %d, want %d", got, len(vmsize.Sizes)+1)
	}
	if got, want := images.TemplateDisks(), []string{"/disks/writable-alpine-nano.ext4", "/disks/writable-debian-small.ext4"}; !reflect.DeepEqual(got, want) {
		t.Errorf("template disks = %v, want %v", got, want)
	}
	if got := images.Names(); !reflect.DeepEqual(got, []string{sandboximage.Default, "debian"}) {
		t.Errorf("names = %v", got)
	}
}

// Pinned images are downloaded only with built templates and a Blob account,
// and a bad WORKER_IMAGES serves none of them; the default image is unaffected.
func TestPinnedImagesNeedBuiltTemplatesAndBlob(t *testing.T) {
	pinned := "debian=v1@" + strings.Repeat("a", 64)
	for name, cfg := range map[string]*workerconfig.Config{
		"no pins":      {},
		"bad pin":      {Images: workerconfig.Images{Pinned: "debian=v1", TemplateSource: "build"}},
		"prebuilt":     {Images: workerconfig.Images{Pinned: pinned, TemplateSource: "prebuilt"}, Blob: workerconfig.Blob{Account: "a"}},
		"no blob acct": {Images: workerconfig.Images{Pinned: pinned, TemplateSource: "build"}},
	} {
		if got := pinnedImages(context.Background(), cfg, firecracker.VMConfig{}, nil); got != nil {
			t.Errorf("%s: pinned images = %+v", name, got)
		}
	}
}

// A pinned image's templates live on disk, one directory per size.
func TestPinnedImageTemplateDirs(t *testing.T) {
	root := t.TempDir()
	images := filepath.Join(root, "images")
	// A cached rootfs with the pinned digest is used without downloading.
	rootfs := filepath.Join(images, "debian", "v1", "rootfs.ext4")
	if err := os.MkdirAll(filepath.Dir(rootfs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootfs, []byte("rootfs"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, err := template.SHA256File(rootfs)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &workerconfig.Config{
		RootDirectory: root,
		Images:        workerconfig.Images{Pinned: "debian=v1@" + sha, TemplateSource: "build", Dir: images},
		Blob:          workerconfig.Blob{Account: "account", Key: "a2V5", Container: "c"}, // never used: the rootfs is cached
	}
	got := pinnedImages(context.Background(), cfg, firecracker.VMConfig{}, nil)
	if len(got) != 1 || got[0].name != "debian" || got[0].coldBoot || got[0].config.RootfsPath != rootfs {
		t.Fatalf("pinned images = %+v", got)
	}
	small, _ := vmsize.ByName("small")
	if dir := got[0].snapshotDir(small); dir != filepath.Join(root, "snapshots", "debian-small") {
		t.Fatalf("template dir = %q", dir)
	}
}

// A pinned image listed twice is served once.
func TestImagePinnedTwiceIsServedOnce(t *testing.T) {
	root := t.TempDir()
	rootfs := filepath.Join(root, "images", "debian", "v1", "rootfs.ext4")
	if err := os.MkdirAll(filepath.Dir(rootfs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootfs, []byte("rootfs"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, err := template.SHA256File(rootfs)
	if err != nil {
		t.Fatal(err)
	}
	pin := "debian=v1@" + sha
	cfg := &workerconfig.Config{
		RootDirectory: root,
		Images:        workerconfig.Images{Pinned: pin + "," + pin, TemplateSource: "build"},
		Blob:          workerconfig.Blob{Account: "account", Key: "a2V5", Container: "c"}, // never used: the rootfs is cached
	}
	if got := pinnedImages(context.Background(), cfg, firecracker.VMConfig{}, nil); len(got) != 1 {
		t.Fatalf("pinned images = %d, want 1", len(got))
	}
}
