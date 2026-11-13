package content

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/vmsize"
	workerconfig "github.com/renderops-ai/renderops-sandbox/worker/internal/config"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/firecracker"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/template"
)

// buildTemplates builds img's snapshot template at each of its sizes, keyed
// by size key. A size whose template can't be built is missing from the
// result: its VMs boot cold if img allows, else it isn't served.
func buildTemplates(vmManager *firecracker.FireCrackerManager, cfg *workerconfig.Config, img image) map[string]*firecracker.SnapshotTemplate {
	out := make(map[string]*firecracker.SnapshotTemplate, len(img.sizes))
	for _, sz := range img.sizes {
		dir := img.snapshotDir(sz)
		var err error
		if dir != cfg.SnapshotDir { // created and given to fcvm at host setup (PrepareHost, provision.sh)
			err = prepareSnapshotDir(dir, cfg.FCRunUID, cfg.FCRunGID)
		}
		var tmpl *firecracker.SnapshotTemplate
		if err == nil {
			tmpl, err = createTemplateWithRetry(vmManager, sizedConfig(img.config, sz), dir, 3)
		}
		switch {
		case err == nil:
			out[sz.Key()] = tmpl
			slog.Info("template ready", "image", img.name, "size", sz.Name, "snap", tmpl.SnapPath)
		case img.coldBoot:
			slog.Warn("template creation failed, falling back to cold boot", "image", img.name, "size", sz.Name, "err", err)
		default:
			// The worker has no pool for this size and answers no_capacity, so
			// the orchestrator places it elsewhere.
			slog.Error("image template failed; not serving this size", "image", img.name, "size", sz.Name, "err", err)
		}
	}
	return out
}

// createTemplateWithRetry wraps CreateTemplate with bounded retries. Template VM
// warm-up occasionally fails because the guest-agent vsock isn't ready in time —
// especially during the startup burst, when several size templates warm up back
// to back and the previous template VM's kernel-side teardown (netns / vsock CID /
// TAP) is still settling. A short settle delay plus a retry turns that transient
// flake into a reliably warm template, so a size never silently drops to cold-boot
// (which disables pause/resume for that size). This mirrors the resume-path vsock
// handshake retry (2103f8f); the host has ample spare capacity, so the retry cost
// is negligible on the rare flaky boot.
func createTemplateWithRetry(mgr *firecracker.FireCrackerManager, cfg firecracker.VMConfig, snapDir string, attempts int) (*firecracker.SnapshotTemplate, error) {
	var lastErr error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			time.Sleep(2 * time.Second) // let the previous template VM's teardown settle
		}
		tmpl, err := mgr.CreateTemplate(context.Background(), cfg, snapDir)
		if err == nil {
			if i > 0 {
				slog.Info("template creation succeeded on retry", "attempt", i+1, "snap_dir", snapDir)
			}
			return tmpl, nil
		}
		lastErr = err
		slog.Warn("template creation failed, retrying", "attempt", i+1, "attempts", attempts, "snap_dir", snapDir, "err", err)
	}
	return nil, lastErr
}

// loadPrebuiltTemplates downloads the configured release from object storage,
// verifies host compatibility, caches its variants on NVMe, and returns per-size
// snapshot templates — no VMs are built. Which release is the default comes from
// config (DEFAULT_TEMPLATE_RELEASE, else the store's active pointer), never a
// hardcoded name.
func loadPrebuiltTemplates(ctx context.Context, cfg *workerconfig.Config) (map[string]*firecracker.SnapshotTemplate, error) {
	baseStore, err := AssetStore(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("TEMPLATE_SOURCE=prebuilt: %w", err)
	}
	repo := template.NewStoreManifestRepository(baseStore)
	artifactStore := template.NewCompressedStore(baseStore)

	cacheDir := cfg.TemplateCacheDir()
	cache, err := template.NewDiskCache(cacheDir, artifactStore, cfg.FCRunUID, cfg.FCRunGID)
	if err != nil {
		return nil, err
	}

	// The default release is EXTERNAL config, not a hardcoded template name.
	releaseID := cfg.Images.DefaultRelease
	if releaseID == "" {
		ptr, ok, aerr := repo.Active(ctx)
		if aerr != nil {
			return nil, fmt.Errorf("resolve active release: %w", aerr)
		}
		if !ok {
			return nil, fmt.Errorf("no DEFAULT_TEMPLATE_RELEASE set and no active release in the store")
		}
		releaseID = ptr.ReleaseID
	}

	m, err := repo.Get(ctx, releaseID)
	if err != nil {
		return nil, fmt.Errorf("get manifest %s: %w", releaseID, err)
	}

	facts, err := template.GatherHostFacts(cfg.RootfsPath, cfg.KernelPath, cfg.FirecrackerBinary, cfg.AssetsPath)
	if err != nil {
		return nil, fmt.Errorf("gather host facts: %w", err)
	}
	if err := template.NewCompatibilityValidator().Compatible(m, facts); err != nil {
		return nil, err
	}
	if err := validateStandardRelease(m); err != nil {
		return nil, err
	}

	out := make(map[string]*firecracker.SnapshotTemplate, len(m.Variants))
	for size, v := range m.Variants {
		cv, cerr := cache.Ensure(ctx, m, size)
		if cerr != nil {
			return nil, fmt.Errorf("cache variant %s: %w", size, cerr)
		}
		out[vmsize.Key(v.VCPUs, v.MemoryMB, v.DiskMB/1024)] = &firecracker.SnapshotTemplate{
			SnapPath:         cv.SnapshotPath,
			MemPath:          cv.MemoryPath,
			RootfsPath:       cfg.RootfsPath, // local asset rootfs, digest-pinned + validated above
			WritableDiskPath: cv.WritableSeedPath,
			VsockPath:        v.VsockPath,
			TapName:          v.TapName,
		}
		slog.Info("prebuilt template cached", "release", releaseID, "size", size)
	}
	return out, nil
}

// validateStandardRelease prevents a malformed or accidentally activated partial
// release from degrading into cold boots for missing sizes.
func validateStandardRelease(m template.Manifest) error {
	for _, sz := range vmsize.Sizes {
		v, ok := m.Variant(sz.Name)
		if !ok {
			return fmt.Errorf("prebuilt release %s is missing required size %q", m.ReleaseID, sz.Name)
		}
		if v.VCPUs != sz.VCPUs || v.MemoryMB != sz.MemoryMB || v.DiskMB != sz.DiskGB*1024 {
			return fmt.Errorf(
				"prebuilt release %s size %q resources are %d vCPU/%d MB/%d MB; expected %d vCPU/%d MB/%d MB",
				m.ReleaseID,
				sz.Name,
				v.VCPUs,
				v.MemoryMB,
				v.DiskMB,
				sz.VCPUs,
				sz.MemoryMB,
				sz.DiskGB*1024,
			)
		}
	}
	return nil
}

// AssetStore is where the worker's images and templates live: S3 when
// S3_ASSETS_BUCKET is set (AWS, instance-role credentials), else Azure Blob
// from the BLOB_* settings. Error: neither is configured.
//
// NOTE: Blob uses the account KEY today. A runtime worker should use a
// READ-ONLY SAS instead (workers run untrusted code and shouldn't hold write
// creds) — a tracked follow-up requiring SAS support in AzureBlobStore.
func AssetStore(ctx context.Context, cfg *workerconfig.Config) (template.ArtifactStore, error) {
	if cfg.S3.AssetsBucket != "" {
		return template.NewS3Store(ctx, cfg.S3.Region, cfg.S3.AssetsBucket)
	}
	if cfg.Blob.Account == "" {
		return nil, fmt.Errorf("no asset store: set S3_ASSETS_BUCKET or BLOB_STORAGE_ACCOUNT")
	}
	return template.NewAzureBlobStore(cfg.Blob.Account, cfg.Blob.Key, cfg.Blob.Container)
}

// CheckpointStore is where paused sandboxes are saved: S3 when
// S3_CHECKPOINT_BUCKET is set, else the Blob checkpoint container. label names
// it without secrets (workers move sandboxes only between equal labels). A
// nil store: durable checkpoints are off.
func CheckpointStore(ctx context.Context, cfg *workerconfig.Config) (store template.ArtifactStore, label string, err error) {
	if !cfg.Checkpoints.Enabled {
		return nil, "", nil
	}
	if bucket := cfg.S3.CheckpointBucket; bucket != "" {
		store, err := template.NewS3Store(ctx, cfg.S3.Region, bucket)
		return store, "s3:" + cfg.S3.Region + "/" + bucket + "/" + cfg.Checkpoints.Prefix, err
	}
	if cfg.Blob.Account == "" {
		return nil, "", nil
	}
	store, err = template.NewAzureBlobStore(cfg.Blob.Account, cfg.Blob.Key, cfg.Checkpoints.Container)
	return store, "azure-blob:" + cfg.Blob.Account + "/" + cfg.Checkpoints.Container + "/" + cfg.Checkpoints.Prefix, err
}
