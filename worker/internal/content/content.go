// Package content is the images a worker serves: each image's rootfs, its
// snapshot template per size and a VM pool per image and size. Build makes
// them at startup; the session manager asks for a pool or a template by
// sandboximage.PoolKey.
package content

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sort"

	"github.com/renderops-ai/renderops-sandbox/shared/sandboximage"
	"github.com/renderops-ai/renderops-sandbox/shared/vmsize"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/cgroup"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/checkpoint"
	workerconfig "github.com/renderops-ai/renderops-sandbox/worker/internal/config"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/firecracker"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/template"
)

// Images are the images a worker serves, with their templates and pools.
type Images struct {
	pools     map[string]*firecracker.VMPool
	templates map[string]*firecracker.SnapshotTemplate
	names     []string
	rootfs    *rootfsCatalog
}

// image is one image a worker serves.
type image struct {
	name    string
	version string               // pinned images only
	sha256  string               // pinned images only: the rootfs checksum, verified at download
	config  firecracker.VMConfig // RootfsPath is the image's rootfs
	sizes   []vmsize.Size
	// snapshotDir is where the image's template at a size is written.
	snapshotDir func(vmsize.Size) string
	// coldBoot: a size whose template can't be built is still served, its VMs
	// booting cold (the default image). Otherwise the size is left out and
	// the orchestrator places its sandboxes on another worker.
	coldBoot bool
}

// Build resolves the images this worker serves and builds their templates
// and pools: the default image from the host's rootfs (cfg.RootfsPath, in
// baseCfg) and the images pinned in WORKER_IMAGES, downloaded from Blob. A
// pinned image that can't be fetched or templated is left out, so the worker
// never advertises a broken image. Build fails only when prebuilt templates
// (TEMPLATE_SOURCE=prebuilt) can't be loaded: production must not silently
// cold-boot.
func Build(ctx context.Context, cfg *workerconfig.Config, vmManager *firecracker.FireCrackerManager, baseCfg firecracker.VMConfig, slotCount int) (*Images, error) {
	out := &Images{pools: map[string]*firecracker.VMPool{}, templates: map[string]*firecracker.SnapshotTemplate{}, rootfs: newRootfsCatalog()}
	if store, err := AssetStore(ctx, cfg); err == nil {
		compressed := template.NewCompressedStore(store)
		imagesDir := cfg.ImagesDir()
		out.rootfs.fetch = func(ctx context.Context, img extraImage) (string, error) {
			return fetchImageRootfs(ctx, compressed, imagesDir, img)
		}
		out.rootfs.publish = func(ctx context.Context, img extraImage, path string) error {
			return publishImageRootfs(ctx, store, img, path)
		}
	}

	def := defaultImage(cfg, baseCfg)
	// Hash the default rootfs now, so checkpoints record it from the start.
	out.rootfs.ref(def.name, def.config.RootfsPath)
	serving := []published{{image: def.name, path: def.config.RootfsPath}}
	var templates map[string]*firecracker.SnapshotTemplate
	if cfg.Images.TemplateSource == "prebuilt" {
		var err error
		if templates, err = loadPrebuiltTemplates(ctx, cfg); err != nil {
			return nil, err
		}
	} else {
		templates = buildTemplates(vmManager, cfg, def)
	}
	out.add(def, templates, vmManager, slotCount)

	for _, img := range pinnedImages(ctx, cfg, baseCfg, parseAgentSizes(cfg.Images.AgentSizes)) {
		templates := buildTemplates(vmManager, cfg, img)
		if len(templates) == 0 {
			continue
		}
		out.add(img, templates, vmManager, slotCount)
		out.rootfs.add(img.config.RootfsPath, checkpoint.ImageRef{Name: img.name, Version: img.version, SHA256: img.sha256})
		serving = append(serving, published{image: img.name, path: img.config.RootfsPath})
		slog.Info("image ready", "image", img.name, "version", img.version, "rootfs", img.config.RootfsPath, "sizes", len(img.sizes))
	}
	sort.Strings(out.names)
	// Every rootfs served here goes to the asset store, for other workers.
	go out.rootfs.publishAll(context.WithoutCancel(ctx), serving)
	return out, nil
}

// defaultImage is the default image (alpine) at every standard size, its
// templates in the snapshot dir: the default size at its root, the others in
// a directory each.
func defaultImage(cfg *workerconfig.Config, baseCfg firecracker.VMConfig) image {
	return image{
		name:   sandboximage.Default,
		config: baseCfg,
		sizes:  vmsize.Sizes,
		snapshotDir: func(sz vmsize.Size) string {
			if sz.IsDefault() {
				return cfg.SnapshotDir
			}
			return filepath.Join(cfg.SnapshotDir, sz.Name)
		},
		coldBoot: true,
	}
}

// add gives each of img's sizes a pool (with its template, from templates by
// size key), leaving out a size without a template unless img boots cold.
func (i *Images) add(img image, templates map[string]*firecracker.SnapshotTemplate, vmManager *firecracker.FireCrackerManager, slotCount int) {
	for _, sz := range img.sizes {
		tmpl := templates[sz.Key()]
		if tmpl == nil && !img.coldBoot {
			continue
		}
		key := sandboximage.PoolKey(img.name, sz.Key())
		szCgroup := cgroup.Config{
			CPUQuotaUS:  sz.CgroupCPUQuotaUS(),
			CPUPeriodUS: vmsize.CgroupCPUPeriodUS,
			MemMaxBytes: sz.CgroupMemMaxBytes(),
		}
		i.templates[key] = tmpl
		i.pools[key] = firecracker.NewVMPoolWithSnapshot(0, slotCount, sizedConfig(img.config, sz), vmManager, szCgroup, tmpl, false, false)
	}
	i.names = append(i.names, img.name)
}

func sizedConfig(cfg firecracker.VMConfig, sz vmsize.Size) firecracker.VMConfig {
	cfg.VCPUCount, cfg.MemSizeMiB, cfg.DiskGB = sz.VCPUs, sz.MemoryMB, sz.DiskGB
	return cfg
}

// prepareSnapshotDir creates a template directory owned by the user
// Firecracker runs as, which writes the snapshot files.
func prepareSnapshotDir(dir string, uid, gid int) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if uid > 0 {
		return os.Chown(dir, uid, gid)
	}
	return nil
}

// Pool is the VM pool for an image at a size (sandboximage.PoolKey); nil when
// this worker doesn't serve it.
func (i *Images) Pool(key string) *firecracker.VMPool { return i.pools[key] }

// Template is the snapshot template for an image at a size; nil when there is
// none (not served, or a default-image size that boots cold).
func (i *Images) Template(key string) *firecracker.SnapshotTemplate { return i.templates[key] }

// DefaultTemplate is the default image's template at the default size; nil
// when it couldn't be built and those VMs boot cold.
func (i *Images) DefaultTemplate() *firecracker.SnapshotTemplate {
	return i.templates[sandboximage.PoolKey(sandboximage.Default, vmsize.Default().Key())]
}

// Names are the images this worker serves, sorted: what it registers with
// the orchestrator.
func (i *Images) Names() []string { return append([]string(nil), i.names...) }

// Pools are every pool, in key order.
func (i *Images) Pools() []*firecracker.VMPool {
	keys := make([]string, 0, len(i.pools))
	for key := range i.pools {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	pools := make([]*firecracker.VMPool, 0, len(keys))
	for _, key := range keys {
		pools = append(pools, i.pools[key])
	}
	return pools
}

// TemplateDisks are the templates' golden writable disks: every restore
// reflink-clones one, so cleanup must never delete them.
func (i *Images) TemplateDisks() []string {
	var disks []string
	for _, t := range i.templates {
		if t != nil && t.WritableDiskPath != "" {
			disks = append(disks, t.WritableDiskPath)
		}
	}
	sort.Strings(disks)
	return disks
}
