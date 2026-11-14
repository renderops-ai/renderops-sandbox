package host

import (
	"log/slog"
	"os"
	"path/filepath"

	"github.com/renderops-ai/renderops-sandbox/worker/internal/firecracker"
)

// RetainedReleasesDir (under the assets) holds the Firecracker releases a
// host keeps after an upgrade, one directory per release with its firecracker
// and jailer: sandboxes paused by an older release resume only with it.
// ops/worker/install.sh moves the release it replaces there.
const RetainedReleasesDir = "firecracker-releases"

// registerRuntimes tells the VM manager which release its binary is and which
// older ones this host keeps. A release that can't run (or, with the jail on,
// has no jailer of its own) is left out, and its paused sandboxes can't resume.
func registerRuntimes(vmManager *firecracker.FireCrackerManager, binary, assetsPath string, jailed bool) {
	current, err := firecracker.BinaryVersion(binary)
	if err != nil {
		slog.Warn("firecracker version unknown: snapshots record none", "binary", binary, "err", err)
	}
	var retained []firecracker.Runtime
	var versions []string
	dirs, _ := filepath.Glob(filepath.Join(assetsPath, RetainedReleasesDir, "*"))
	for _, dir := range dirs {
		if dir == filepath.Dir(binary) {
			continue // the current release (assets/firecracker links into its directory)
		}
		logger := slog.With("dir", dir)
		bin := filepath.Join(dir, "firecracker")
		version, err := firecracker.BinaryVersion(bin)
		if err != nil {
			logger.Warn("kept firecracker release can't run; its paused sandboxes can't resume", "err", err)
			continue
		}
		rt := firecracker.Runtime{Version: version, Binary: bin}
		if jailer := filepath.Join(dir, "jailer"); isExecutable(jailer) {
			rt.Jailer = jailer
		} else if jailed {
			logger.Warn("kept firecracker release has no jailer; its paused sandboxes can't resume", "version", version)
			continue
		}
		retained = append(retained, rt)
		versions = append(versions, version)
	}
	vmManager.SetRuntimes(current, retained)
	slog.Info("firecracker releases", "current", current, "retained", versions)
}

// resolveLink is path with symlinks resolved, or path when that fails.
func resolveLink(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}
