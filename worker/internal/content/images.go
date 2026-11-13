package content

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/sandboximage"
	"github.com/renderops-ai/renderops-sandbox/shared/vmsize"
	workerconfig "github.com/renderops-ai/renderops-sandbox/worker/internal/config"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/firecracker"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/template"
)

// Images served next to the default Alpine image. Each is a rootfs built by the
// "Agents image" workflow and stored in the asset store (S3 or Blob) as
//
//	rootfs-release/<image>/<version>/rootfs.ext4   (gzip, read via CompressedStore)
//
// and pinned per worker in WORKER_IMAGES ("agents=<version>@<sha256>,..."), which
// the deploy writes from ops/worker/images.lock.

type extraImage struct {
	Name    string
	Version string
	SHA256  string
}

var extraImagePattern = regexp.MustCompile(`^([a-z0-9][a-z0-9._-]{0,63})=([A-Za-z0-9][A-Za-z0-9._-]{0,127})@([0-9a-f]{64})$`)

func parseWorkerImages(value string) ([]extraImage, error) {
	var images []extraImage
	for _, entry := range strings.Split(value, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		m := extraImagePattern.FindStringSubmatch(entry)
		if m == nil {
			return nil, fmt.Errorf("invalid WORKER_IMAGES entry %q (want image=version@sha256)", entry)
		}
		if m[1] == sandboximage.Default {
			return nil, fmt.Errorf("WORKER_IMAGES must not list the default image %q", m[1])
		}
		images = append(images, extraImage{Name: m[1], Version: m[2], SHA256: m[3]})
	}
	return images, nil
}

// parseAgentSizes is the set of agent sizes (vmsize.AgentSizes) this worker
// builds templates and pools for: WORKER_AGENT_SIZES, comma-separated names
// ("large" works as 2cpu-4gb); unknown names are ignored with a warning. Its
// default (workerconfig) is the original agents size and the agent default:
// bigger sizes are opt-in per worker, since each one costs a template (its
// full guest memory on disk) at every start.
func parseAgentSizes(spec string) map[string]bool {
	out := map[string]bool{}
	for _, name := range strings.Split(spec, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		sz, err := vmsize.ByName(name)
		if err != nil {
			slog.Warn("WORKER_AGENT_SIZES: unknown size ignored", "size", name, "err", err)
			continue
		}
		out[sz.Name] = true
	}
	return out
}

// imageSizes returns the sizes an image is served at on this worker: the
// standard menu for the default image, else the image's sizes (sandboximage).
// served (WORKER_AGENT_SIZES; nil serves them all) limits only the agent
// sizes, whose templates are large; standard sizes are always served.
func imageSizes(image string, served map[string]bool) []vmsize.Size {
	if image == sandboximage.Default {
		return vmsize.Sizes
	}
	var sizes []vmsize.Size
	for _, name := range sandboximage.Sizes(image) {
		sz, err := vmsize.ByName(name)
		if err != nil || (served != nil && isAgentSize(sz) && !served[sz.Name]) {
			continue
		}
		sizes = append(sizes, sz)
	}
	return sizes
}

func isAgentSize(sz vmsize.Size) bool {
	return slices.ContainsFunc(vmsize.AgentSizes, func(a vmsize.Size) bool { return a.Name == sz.Name })
}

// pinnedImages fetches the rootfs of each image pinned in WORKER_IMAGES. An
// image that can't be fetched, or has no size this worker serves, is left out
// (logged). Rootfs files are cached in WORKER_IMAGES_DIR (default
// ROOT_DIRECTORY/images); an NVMe worker points it at its local disk, which a
// VM stop can wipe, and the files are simply fetched again.
func pinnedImages(ctx context.Context, cfg *workerconfig.Config, baseCfg firecracker.VMConfig, served map[string]bool) []image {
	pinned, err := parseWorkerImages(cfg.Images.Pinned)
	if err != nil {
		slog.Error("extra images disabled", "err", err)
		return nil
	}
	if len(pinned) == 0 {
		return nil
	}
	if cfg.Images.TemplateSource != "build" {
		slog.Warn("extra images need TEMPLATE_SOURCE=build; not serving them", "count", len(pinned))
		return nil
	}
	baseStore, err := AssetStore(ctx, cfg)
	if err != nil {
		slog.Error("extra images disabled", "err", err)
		return nil
	}
	store := template.NewCompressedStore(baseStore)

	var images []image
	seen := map[string]bool{}
	for _, p := range pinned {
		logger := slog.With("image", p.Name, "version", p.Version)
		if seen[p.Name] {
			logger.Error("image pinned twice in WORKER_IMAGES; serving the version fetched first")
			continue
		}
		sizes := imageSizes(p.Name, served)
		if len(sizes) == 0 {
			logger.Error("image has no sizes this worker serves (sandboximage, WORKER_AGENT_SIZES); not serving it")
			continue
		}
		rootfs, err := fetchImageRootfs(ctx, store, cfg.ImagesDir(), p)
		if err != nil {
			logger.Error("fetch image rootfs failed; not serving it", "err", err)
			continue
		}
		seen[p.Name] = true
		imageCfg := baseCfg
		imageCfg.RootfsPath = rootfs
		name := p.Name
		images = append(images, image{
			name:    name,
			version: p.Version,
			sha256:  p.SHA256,
			config:  imageCfg,
			sizes:   sizes,
			// On disk, not /dev/shm: these templates are large (4 GB of guest memory).
			snapshotDir: func(sz vmsize.Size) string {
				return filepath.Join(cfg.RootDirectory, "snapshots", name+"-"+sz.Name)
			},
		})
	}
	return images
}

// fetchImageRootfs returns the local path of a pinned image rootfs, downloading and
// verifying it on first use. Versions are cached side by side and never modified.
func fetchImageRootfs(ctx context.Context, store template.ArtifactStore, dir string, img extraImage) (string, error) {
	path := filepath.Join(dir, img.Name, img.Version, "rootfs.ext4")
	if sum, err := template.SHA256File(path); err == nil {
		if sum == img.SHA256 {
			return path, nil
		}
		return "", fmt.Errorf("cached %s has sha256 %s, pinned %s", path, sum, img.SHA256)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("create image dir: %w", err)
	}
	key := fmt.Sprintf("rootfs-release/%s/%s/rootfs.ext4", img.Name, img.Version)
	slog.Info("downloading image rootfs", "image", img.Name, "key", key)
	rc, err := store.Get(ctx, key)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", key, err)
	}
	defer rc.Close()

	tmp, err := os.CreateTemp(filepath.Dir(path), ".rootfs-*.ext4")
	if err != nil {
		return "", fmt.Errorf("create temp rootfs: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op after the rename below succeeds
	hash := sha256.New()
	if err := writeSparse(tmp, io.TeeReader(rc, hash)); err != nil {
		tmp.Close()
		return "", fmt.Errorf("write %s: %w", key, err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp rootfs: %w", err)
	}
	if sum := hex.EncodeToString(hash.Sum(nil)); sum != img.SHA256 {
		return "", fmt.Errorf("%s has sha256 %s, pinned %s", key, sum, img.SHA256)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return "", fmt.Errorf("chmod rootfs: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", fmt.Errorf("install rootfs: %w", err)
	}
	return path, nil
}

// publishImageRootfs stores the rootfs at path as img's release in the
// asset store (gzip, read via CompressedStore), with a SHA256SUMS like the
// image workflow writes. A release already there is left as it is: versions
// are immutable.
func publishImageRootfs(ctx context.Context, store template.ArtifactStore, img extraImage, path string) error {
	prefix := fmt.Sprintf("rootfs-release/%s/%s/", img.Name, img.Version)
	if _, exists, err := store.Stat(ctx, prefix+"rootfs.ext4"); err != nil {
		return fmt.Errorf("check %srootfs.ext4: %w", prefix, err)
	} else if exists {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open rootfs: %w", err)
	}
	defer f.Close()
	start := time.Now()
	if err := template.NewCompressedStore(store).Put(ctx, prefix+"rootfs.ext4", f); err != nil {
		return fmt.Errorf("upload %srootfs.ext4: %w", prefix, err)
	}
	sums := fmt.Sprintf("%s  rootfs.ext4\n", img.SHA256)
	if err := store.Put(ctx, prefix+"SHA256SUMS", strings.NewReader(sums)); err != nil {
		return fmt.Errorf("upload %sSHA256SUMS: %w", prefix, err)
	}
	slog.Info("published image rootfs", "image", img.Name, "version", img.Version, "sha256", img.SHA256,
		"ms", time.Since(start).Milliseconds())
	return nil
}

// writeSparse copies r into f, seeking over all-zero blocks so a mostly empty
// ext4 image does not occupy its full size on disk.
func writeSparse(f *os.File, r io.Reader) error {
	const block = 64 << 10
	buf := make([]byte, block)
	zero := make([]byte, block)
	var size int64
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			if bytes.Equal(buf[:n], zero[:n]) {
				if _, serr := f.Seek(int64(n), io.SeekCurrent); serr != nil {
					return serr
				}
			} else if _, werr := f.Write(buf[:n]); werr != nil {
				return werr
			}
			size += int64(n)
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return f.Truncate(size)
		}
		if err != nil {
			return err
		}
	}
}
