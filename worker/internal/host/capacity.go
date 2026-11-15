package host

import (
	"math"

	workerconfig "github.com/renderops-ai/renderops-sandbox/worker/internal/config"
)

// CapacityConfig is what bounds the sandboxes running at once: one network
// slot each. Paused sandboxes hold no slot, CPU or memory (only disk), so
// nothing caps how many a worker keeps.
type CapacityConfig struct {
	PhysicalVCPUs        int
	CPUOvercommitRatio   float64
	NetworkSlots         int
	NetworkSlotsExplicit bool
}

// resolveCapacity derives the network slots: vCPUs × the CPU over-commit ratio
// (E2B's default is 4; memory is not over-committed), unless SLOT_COUNT sets
// them. CPU, memory and disk admission bound the running sandboxes further.
func resolveCapacity(c workerconfig.Capacity) CapacityConfig {
	networkSlots := int(math.Floor(float64(c.AllocatableVCPUs) * c.CPUOvercommitRatio))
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
		NetworkSlots:         networkSlots,
		NetworkSlotsExplicit: explicit,
	}
}
