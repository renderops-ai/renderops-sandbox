package content

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"

	"github.com/renderops-ai/renderops-sandbox/shared/sandboximage"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/checkpoint"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/template"
)

// rootfsCatalog knows which exact rootfs each local rootfs file is (image,
// version, sha256), so a checkpoint can record it and another worker can find
// or fetch the same one. Hashing a rootfs takes seconds, so a file whose hash
// is not known yet is hashed in the background and reported without one.
type rootfsCatalog struct {
	mu      sync.Mutex
	byPath  map[string]checkpoint.ImageRef
	hashing map[string]bool
	hash    func(path string) (string, error) // test seam; template.SHA256File

	// fetch downloads a pinned image's rootfs from Blob; nil without Blob.
	fetch func(ctx context.Context, img extraImage) (string, error)
}

func newRootfsCatalog() *rootfsCatalog {
	return &rootfsCatalog{
		byPath:  map[string]checkpoint.ImageRef{},
		hashing: map[string]bool{},
		hash:    template.SHA256File,
	}
}

// add records a rootfs whose sha256 is known (a pinned image, verified at download).
func (c *rootfsCatalog) add(path string, ref checkpoint.ImageRef) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.byPath[path] = ref
}

// ref is the exact rootfs at path, used by image. SHA256 is empty while the
// file is being hashed (or when it can't be), and such a checkpoint can't move.
func (c *rootfsCatalog) ref(image, path string) checkpoint.ImageRef {
	if path == "" {
		return checkpoint.ImageRef{Name: image}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ref, ok := c.byPath[path]; ok {
		return ref
	}
	ref := checkpoint.ImageRef{Name: image, Version: versionFromPath(image, path)}
	if !c.hashing[path] {
		c.hashing[path] = true
		go c.hashInBackground(path, ref)
	}
	return ref
}

func (c *rootfsCatalog) hashInBackground(path string, ref checkpoint.ImageRef) {
	sum, err := c.hash(path)
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.hashing, path)
	if err != nil {
		slog.Warn("hash rootfs failed; its checkpoints cannot move to another worker", "path", path, "err", err)
		return
	}
	ref.SHA256 = sum
	c.byPath[path] = ref
}

// ensure returns a local file holding exactly ref's rootfs: one this worker
// already has, or a pinned image's version downloaded from Blob.
func (c *rootfsCatalog) ensure(ctx context.Context, ref checkpoint.ImageRef) (string, error) {
	if ref.SHA256 == "" {
		return "", errors.New("the checkpoint does not record its rootfs checksum")
	}
	c.mu.Lock()
	for path, known := range c.byPath {
		if known.SHA256 == ref.SHA256 {
			c.mu.Unlock()
			return path, nil
		}
	}
	fetch := c.fetch
	c.mu.Unlock()

	if ref.Name == sandboximage.Default || ref.Version == "" {
		// The default image's versions are not in Blob.
		return "", fmt.Errorf("rootfs %s %s (sha256 %s) is not on this worker", ref.Name, ref.Version, ref.SHA256)
	}
	if fetch == nil {
		return "", fmt.Errorf("rootfs %s %s is not on this worker and Blob is not configured", ref.Name, ref.Version)
	}
	path, err := fetch(ctx, extraImage{Name: ref.Name, Version: ref.Version, SHA256: ref.SHA256})
	if err != nil {
		return "", fmt.Errorf("fetch rootfs %s %s: %w", ref.Name, ref.Version, err)
	}
	c.add(path, ref)
	return path, nil
}

// versionFromPath reads the version from the rootfs layouts the worker uses:
// <images dir>/<image>/<version>/rootfs.ext4 for pinned images and
// .../versions/rootfs-<version>.ext4 for the default one.
func versionFromPath(image, path string) string {
	base := filepath.Base(path)
	if base == "rootfs.ext4" && filepath.Base(filepath.Dir(filepath.Dir(path))) == image {
		return filepath.Base(filepath.Dir(path))
	}
	if strings.HasPrefix(base, "rootfs-") && strings.HasSuffix(base, ".ext4") {
		return strings.TrimSuffix(strings.TrimPrefix(base, "rootfs-"), ".ext4")
	}
	return ""
}

// RootfsRef identifies the exact rootfs at path, which image runs on, for a
// checkpoint. SHA256 is empty while the worker is still hashing the file.
func (i *Images) RootfsRef(image, path string) checkpoint.ImageRef {
	if i.rootfs == nil {
		return checkpoint.ImageRef{Name: image}
	}
	return i.rootfs.ref(image, path)
}

// EnsureRootfs returns a local path holding exactly ref's rootfs, downloading
// a pinned image's version from Blob if this worker doesn't have it.
func (i *Images) EnsureRootfs(ctx context.Context, ref checkpoint.ImageRef) (string, error) {
	if i.rootfs == nil {
		return "", errors.New("this worker has no rootfs catalog")
	}
	return i.rootfs.ensure(ctx, ref)
}
