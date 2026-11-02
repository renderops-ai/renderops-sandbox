package host

import (
	"math"

	workerconfig "github.com/renderops-ai/renderops-sandbox/worker/internal/config"
)

// CapacityConfig separates the number of retained sessions from the number of
// network slots needed by concurrently active microVMs.
type CapacityConfig struct {
	PhysicalVCPUs        int
	CPUOvercommitRatio   float64
	MaxSessions          int
	NetworkSlots         int
	NetworkSlotsExplicit bool
}

// resolveCapacity derives the network slots: vCPUs × the CPU over-commit ratio
// (E2B's default is 4; memory is not over-committed), at most one per session,
// unless SLOT_COUNT sets them.
func resolveCapacity(c workerconfig.Capacity) CapacityConfig {
	networkSlots := int(math.Floor(float64(c.AllocatableVCPUs) * c.CPUOvercommitRatio))
	if networkSlots > c.MaxSessions {
		networkSlots = c.MaxSessions
	}
	if networkSlots < 1 {
		networkSlots = 1
	}

	explicit := false
	if c.SlotCount > 0 {
		networkSlots = c.SlotCount
		explicit = true
	}

	return CapacityConfig{
		PhysicalVCPUs:        c.AllocatableVCPUs,
		CPUOvercommitRatio:   c.CPUOvercommitRatio,
		MaxSessions:          c.MaxSessions,
		NetworkSlots:         networkSlots,
		NetworkSlotsExplicit: explicit,
	}
}
