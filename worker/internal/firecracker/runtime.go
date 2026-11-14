package firecracker

import (
	"fmt"
	"os/exec"
	"sort"
	"strings"
)

// Runtime is one Firecracker release on this host: its VMM and the jailer
// from the same release. A memory snapshot restores only with the release
// that took it: each release has its own snapshot format, and a newer one
// refuses an older one's snapshots. So a host upgraded to a new release keeps
// the previous ones until the sandboxes they paused are gone.
type Runtime struct {
	// Version is the first line of `firecracker --version`, e.g.
	// "Firecracker v1.7.0": what snapshots and checkpoints record.
	Version string
	Binary  string
	Jailer  string // "" when this host doesn't jail VMs
}

// SetRuntimes names the release BinaryPath is (current) and the older ones
// this host keeps for the snapshots they took. Without it every snapshot
// restores with BinaryPath, as before.
func (f *FireCrackerManager) SetRuntimes(currentVersion string, retained []Runtime) {
	f.runtimeMu.Lock()
	defer f.runtimeMu.Unlock()
	f.currentVersion = strings.TrimSpace(currentVersion)
	f.retained = make(map[string]Runtime, len(retained))
	for _, rt := range retained {
		rt.Version = strings.TrimSpace(rt.Version)
		if rt.Version == "" || rt.Version == f.currentVersion {
			continue
		}
		f.retained[rt.Version] = rt
	}
}

// CurrentVersion is the release new VMs and snapshots use; "" when unknown.
func (f *FireCrackerManager) CurrentVersion() string {
	f.runtimeMu.RLock()
	defer f.runtimeMu.RUnlock()
	return f.currentVersion
}

// RetainedVersions are the older releases this host can still restore with.
func (f *FireCrackerManager) RetainedVersions() []string {
	f.runtimeMu.RLock()
	defer f.runtimeMu.RUnlock()
	versions := make([]string, 0, len(f.retained))
	for version := range f.retained {
		versions = append(versions, version)
	}
	sort.Strings(versions)
	return versions
}

// runtimeFor is the release to restore a snapshot taken by version with: the
// current one for "" (a snapshot from before versions were recorded, or a
// template built at start) or its own version, else a retained one.
func (f *FireCrackerManager) runtimeFor(version string) (Runtime, error) {
	f.runtimeMu.RLock()
	defer f.runtimeMu.RUnlock()
	current := Runtime{Version: f.currentVersion, Binary: f.BinaryPath}
	if f.jailCfg != nil {
		current.Jailer = f.jailCfg.JailerPath
	}
	version = strings.TrimSpace(version)
	if version == "" || version == f.currentVersion {
		return current, nil
	}
	if rt, ok := f.retained[version]; ok {
		return rt, nil
	}
	return Runtime{}, fmt.Errorf("snapshot was taken by %s, which this worker no longer has (it runs %s)", version, f.currentVersion)
}

// jailConfigFor is the jail config with rt's jailer: a release's VMM runs in
// its own release's jailer.
func (f *FireCrackerManager) jailConfigFor(rt Runtime) JailConfig {
	cfg := *f.jailCfg
	if rt.Jailer != "" {
		cfg.JailerPath = rt.Jailer
	}
	return cfg
}

// BinaryVersion is a Firecracker binary's version: the first line of
// `firecracker --version`, e.g. "Firecracker v1.7.0".
func BinaryVersion(binary string) (string, error) {
	out, err := exec.Command(binary, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("%s --version: %w", binary, err)
	}
	line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0])
	if !strings.HasPrefix(line, "Firecracker v") {
		return "", fmt.Errorf("%s --version printed %q", binary, line)
	}
	return line, nil
}

// Jailed reports whether this host restores jailed snapshots (WORKER_JAILER on
// or restore-only), so every release it keeps needs its own jailer.
func (f *FireCrackerManager) Jailed() bool { return f.jailCfg != nil }
