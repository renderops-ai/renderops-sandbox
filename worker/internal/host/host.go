// Package host prepares a machine to run Firecracker VMs and is shared by the
// worker (which serves sandboxes) and the template-builder (which builds
// templates). Both need the same host readiness: unpack + validate assets,
// provision the fcvm user and network slots, init cgroups, and construct the
// Firecracker manager. Extracting it here keeps the two binaries in lockstep
// instead of duplicating startup logic.
package host

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/renderops-ai/renderops-sandbox/worker/internal/bootstrap"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/cgroup"
	workerconfig "github.com/renderops-ai/renderops-sandbox/worker/internal/config"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/firecracker"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/writabledisk"
)

// Host is the result of Init: the resolved config plus the ready-to-use manager.
type Host struct {
	Config        *workerconfig.Config
	VMManager     *firecracker.FireCrackerManager
	Capacity      CapacityConfig
	SlotCount     int
	MaxProvisions int
}

// Init loads config and brings the host up to the point where VMs can be booted:
// EnsureAssets -> ValidateAssets -> Provision -> cgroup.Init -> NewFirecrackerManager.
// In HostValidationMode "warn" (dev on a non-KVM box) a failed bootstrap step is
// logged and skipped; in strict mode it returns an error. cgroup.Init failure is
// always non-fatal (limits simply won't be enforced), matching the worker today.
func Init() (*Host, error) {
	cfg, err := workerconfig.Load()
	if err != nil {
		return nil, fmt.Errorf("load worker config: %w", err)
	}
	for _, warning := range cfg.Warnings {
		slog.Warn("startup warning", "message", warning)
	}

	capacity := resolveCapacity()
	slotCount := capacity.NetworkSlots
	maxProvisions := envInt("MAX_CONCURRENT_PROVISIONS", runtime.NumCPU())
	slog.Info(
		"worker capacity resolved",
		"physical_vcpus", capacity.PhysicalVCPUs,
		"cpu_overcommit_ratio", capacity.CPUOvercommitRatio,
		"max_sessions", capacity.MaxSessions,
		"network_slots", capacity.NetworkSlots,
		"network_slots_explicit", capacity.NetworkSlotsExplicit,
	)

	// step honors warn-vs-strict host validation: warn logs and continues, strict fails.
	step := func(stage string, err error) error {
		if err == nil {
			return nil
		}
		if cfg.HostValidationMode == "warn" {
			slog.Warn("bootstrap step skipped", "stage", stage, "err", err)
			return nil
		}
		return fmt.Errorf("bootstrap %s: %w", stage, err)
	}

	if err := step("assets", bootstrap.EnsureAssets(cfg.RootDirectory)); err != nil {
		return nil, err
	}
	if err := step("assets-validate", cfg.ValidateAssets()); err != nil {
		return nil, err
	}
	if uid, gid, perr := bootstrap.Provision(bootstrap.ProvisionParams{
		Root:        cfg.RootDirectory,
		SlotCount:   slotCount,
		SocketDir:   cfg.SocketDir,
		SnapshotDir: cfg.SnapshotDir,
		AssetsDir:   cfg.AssetsPath,
	}); perr != nil {
		if err := step("provision", perr); err != nil {
			return nil, err
		}
	} else {
		cfg.FCRunUID, cfg.FCRunGID = uid, gid
		slog.Info("host provisioned", "fc_uid", uid, "fc_gid", gid, "slots", slotCount)
	}

	if err := cgroup.Init(); err != nil {
		slog.Warn("cgroup init failed, limits will not be enforced", "err", err)
	}

	writableDisks, err := writabledisk.New(writabledisk.Config{
		Backend:   cfg.ActiveDiskBackend,
		Root:      cfg.ActiveDiskDir,
		CloneMode: cfg.ActiveDiskCloneMode,
	})
	if err != nil {
		return nil, fmt.Errorf("initialize writable disk store: %w", err)
	}

	vmManager := firecracker.NewFirecrackerManager(
		cfg.SocketDir, cfg.AssetsPath, cfg.FirecrackerBinary, writableDisks,
		slotCount, maxProvisions, cfg.FCRunUID, cfg.FCRunGID,
	)
	if err := enableJail(vmManager, cfg.AssetsPath, writableDisks.Root()); err != nil {
		return nil, err
	}

	return &Host{
		Config:        cfg,
		VMManager:     vmManager,
		Capacity:      capacity,
		SlotCount:     slotCount,
		MaxProvisions: maxProvisions,
	}, nil
}

// enableJail sets up per-VM jails from WORKER_JAILER. Every VM is jailed by
// default (unset or "on"), so a new worker isolates sandboxes without any
// configuration. "restore-only" jails nothing new but still restores snapshots
// taken in a jail (for switching off while jailed sandboxes are paused); "off"
// runs VMs unjailed. Any other value, or a jail that can't be set up, stops
// startup rather than run VMs without the isolation that was expected.
func enableJail(m *firecracker.FireCrackerManager, assetsPath, diskRoot string) error {
	mode := strings.TrimSpace(os.Getenv("WORKER_JAILER"))
	switch mode {
	case "":
		mode = "on"
	case "on", "restore-only":
	case "off":
		slog.Warn("per-VM jail is switched off: sandboxes run unjailed", "component", "worker", "env", "WORKER_JAILER=off")
		return nil
	default:
		return fmt.Errorf("WORKER_JAILER=%q: want on (the default), restore-only or off", mode)
	}
	cfg := firecracker.JailConfig{
		JailerPath: envString("JAILER_PATH", filepath.Join(assetsPath, "jailer")),
		BaseDir:    envString("JAIL_BASE_DIR", filepath.Join(diskRoot, "jail")),
		AssetsDir:  envString("JAIL_ASSETS_DIR", filepath.Join(diskRoot, "jail-assets")),
		UIDBase:    envInt("JAIL_UID_BASE", 100000),
	}
	if err := m.EnableJail(cfg, mode == "on"); err != nil {
		return fmt.Errorf("WORKER_JAILER=%s: %w", mode, err)
	}
	m.PrepareJailerMountNS()
	m.PrepareJailSlots()
	return nil
}

func envString(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}
