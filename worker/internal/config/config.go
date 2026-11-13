package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/renderops-ai/renderops-sandbox/worker/internal/bootstrap"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/writabledisk"
)

type Config struct {
	RootDirectory       string // ROOT_DIRECTORY on the worker host; all agent paths derive from it
	AssetsPath          string
	KernelPath          string
	RootfsPath          string
	InitrdPath          string
	FirecrackerBinary   string
	SocketDir           string
	ActiveDiskBackend   string
	ActiveDiskDir       string
	ActiveDiskCloneMode writabledisk.CloneMode
	SnapshotDir         string
	HostValidationMode  string
	FCRunUID            int // uid Firecracker VMMs drop to via setpriv; 0 = run as root (disabled)
	FCRunGID            int // gid Firecracker VMMs drop to via setpriv; 0 = run as root (disabled)

	Jail        Jail
	Capacity    Capacity
	Identity    Identity
	Images      Images
	Blob        Blob
	S3          S3
	Checkpoints Checkpoints
	Sessions    Sessions
	Services    Services
	Shutdown    Shutdown
	Log         Log

	// Warnings are the settings Load ignored and what PrepareHost found
	// missing on the host; startup logs them.
	Warnings []string

	paths hostPaths
}

// Load reads every worker setting from the environment (settings.go). It
// never fails: a value it can't use is ignored with a warning. The host paths
// are resolved later, by PrepareHost. It does not read or require a database
// URL because persistence belongs to the control plane.
func Load() *Config {
	return load(os.Getenv)
}

// LoadBuilder reads the template-builder's own settings, with the values it
// ignored.
func LoadBuilder() (Builder, []string) {
	return loadBuilder(os.Getenv)
}

// PrepareHost resolves the host paths, creates the directories the worker
// needs and checks the host can run Firecracker.
func (c *Config) PrepareHost() error {
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("get working directory: %w", err)
	}

	// ROOT_DIRECTORY is the agent's anchor on the worker host — every path below
	// derives from it. Establish the directory tree before resolving any path so
	// $ROOT/assets, $ROOT/sockets etc. exist to be found.
	c.RootDirectory, err = resolveRoot(c.paths.root)
	if err != nil {
		return fmt.Errorf("resolve root directory: %w", err)
	}
	if err := bootstrap.EnsureLayout(c.RootDirectory); err != nil {
		return err
	}

	c.AssetsPath, err = resolvePath(
		c.paths.assets,
		[]string{
			filepath.Join(c.RootDirectory, "assets"),
			"/app/assets",
			filepath.Join(cwd, "assets"),
			filepath.Join(cwd, "..", "assets"),
		},
		true,
	)
	if err != nil {
		return fmt.Errorf("resolve assets path: %w", err)
	}

	// Firecracker binary + VM assets default to the pushed bundle under
	// $ROOT/assets. Existence is deliberately NOT checked here: the agent's
	// bootstrap (bootstrap.EnsureAssets) unpacks the bundle first, then calls
	// c.ValidateAssets(). This lets a freshly allocated VM start with an empty
	// assets dir and populate it before validating.
	c.FirecrackerBinary = defaultString(c.paths.firecracker, filepath.Join(c.AssetsPath, "firecracker"))
	if abs, aerr := filepath.Abs(c.FirecrackerBinary); aerr == nil {
		c.FirecrackerBinary = abs
	}

	// Guest kernel: by default the activated version under assets
	// (ops/worker/activate-kernel.sh); KERNEL_PATH points at a specific file.
	c.KernelPath = defaultString(c.paths.kernel, filepath.Join(c.AssetsPath, "kernel", "vmlinux"))
	if abs, aerr := filepath.Abs(c.KernelPath); aerr == nil {
		c.KernelPath = abs
	}
	c.RootfsPath = filepath.Join(c.AssetsPath, "rootfs", "rootfs-alpine.ext4")
	c.InitrdPath = filepath.Join(c.AssetsPath, "initramfs.cpio.gz")

	c.SocketDir = defaultString(c.paths.socketDir, filepath.Join(c.RootDirectory, "sockets"))
	c.SocketDir, err = filepath.Abs(c.SocketDir)
	if err != nil {
		return fmt.Errorf("resolve socket dir: %w", err)
	}
	if err := os.MkdirAll(c.SocketDir, 0755); err != nil {
		return fmt.Errorf("create socket dir %q: %w", c.SocketDir, err)
	}

	c.ActiveDiskBackend = defaultString(c.paths.activeDiskBackend, writabledisk.BackendFilesystem)
	c.ActiveDiskDir = defaultString(c.paths.activeDiskDir, c.SocketDir)
	c.ActiveDiskDir, err = filepath.Abs(c.ActiveDiskDir)
	if err != nil {
		return fmt.Errorf("resolve active disk dir: %w", err)
	}
	c.ActiveDiskCloneMode, err = writabledisk.ParseCloneMode(c.paths.activeDiskCloneMode)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.ActiveDiskDir, 0750); err != nil {
		return fmt.Errorf("create active disk dir %q: %w", c.ActiveDiskDir, err)
	}

	c.SnapshotDir, err = filepath.Abs(c.paths.snapshotDir)
	if err != nil {
		return fmt.Errorf("resolve snapshot dir: %w", err)
	}
	if err := os.MkdirAll(c.SnapshotDir, 0755); err != nil {
		return fmt.Errorf("create snapshot dir %q: %w", c.SnapshotDir, err)
	}

	warnings, err := validateHost(c.HostValidationMode)
	if err != nil {
		return err
	}
	c.Warnings = append(c.Warnings, warnings...)
	return nil
}

// ImagesDir is where pinned image rootfs files are cached (WORKER_IMAGES_DIR).
func (c *Config) ImagesDir() string {
	return defaultString(c.Images.Dir, filepath.Join(c.RootDirectory, "images"))
}

// TemplateCacheDir is where prebuilt templates are cached (TEMPLATE_CACHE_DIR).
func (c *Config) TemplateCacheDir() string {
	return defaultString(c.Images.TemplateCacheDir, filepath.Join(c.RootDirectory, "template-cache"))
}

// LogSpoolDir is where guest output waits to be sent (WORKER_LOG_SPOOL_DIR).
func (c *Config) LogSpoolDir() string {
	return defaultString(c.Services.LogSpoolDir, filepath.Join(c.RootDirectory, "logs", "pending"))
}

// ValidateAssets checks that the VM assets and Firecracker binary are usable.
// The worker calls this after bootstrap has unpacked the asset bundle.
func (c *Config) ValidateAssets() error {
	if err := requireFile(c.KernelPath); err != nil {
		return fmt.Errorf("kernel asset invalid: %w", err)
	}
	if err := requireFile(c.RootfsPath); err != nil {
		return fmt.Errorf("rootfs asset invalid: %w", err)
	}
	if err := requireFile(c.InitrdPath); err != nil {
		return fmt.Errorf("initramfs asset invalid: %w", err)
	}
	if err := requireExecutable(c.FirecrackerBinary); err != nil {
		return fmt.Errorf("firecracker binary invalid: %w", err)
	}
	return nil
}

func defaultString(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// resolveRoot turns ROOT_DIRECTORY (default "~/aman") into an absolute path,
// expanding a leading ~ against the agent user's home. This is the one place a
// remote path is anchored — everything else derives from it, so nothing is
// hardcoded (plan.md invariant).
func resolveRoot(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = "~/aman"
	}
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand ~ in ROOT_DIRECTORY: %w", err)
		}
		raw = filepath.Join(home, strings.TrimPrefix(raw, "~"))
	}
	return filepath.Abs(raw)
}

func resolvePath(explicit string, candidates []string, wantDir bool) (string, error) {
	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err != nil {
			return "", err
		}
		return abs, nil
	}

	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err != nil {
			continue
		}
		if wantDir && info.IsDir() {
			return filepath.Abs(candidate)
		}
		if !wantDir && !info.IsDir() {
			return filepath.Abs(candidate)
		}
	}

	kind := "file"
	if wantDir {
		kind = "directory"
	}
	return "", fmt.Errorf("no %s found; set the relevant environment variable explicitly", kind)
}

func requireFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("%q is a directory", path)
	}
	return nil
}

func requireExecutable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("%q is a directory", path)
	}
	if info.Mode()&0111 == 0 {
		return fmt.Errorf("%q is not executable", path)
	}
	return nil
}

func validateHost(mode string) ([]string, error) {
	var warnings []string

	if runtime.GOOS != "linux" {
		msg := fmt.Sprintf("host OS %q is unsupported for Firecracker; run the API on Linux", runtime.GOOS)
		if mode == "warn" {
			return []string{msg}, nil
		}
		return nil, errors.New(msg)
	}

	if _, err := os.Stat("/dev/kvm"); err != nil {
		msg := "missing /dev/kvm; Firecracker requires KVM on the host"
		if mode == "warn" {
			warnings = append(warnings, msg)
		} else {
			return nil, errors.New(msg)
		}
	}

	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		warnings = append(warnings, "cgroup v2 controller file not found; CPU and memory limits may not be enforced")
	}

	return warnings, nil
}
