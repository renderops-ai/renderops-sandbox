package host

import (
	"testing"

	workerconfig "github.com/renderops-ai/renderops-sandbox/worker/internal/config"
)

func TestResolveCapacityDefaultsToFourTimesCPU(t *testing.T) {
	t.Setenv("WORKER_ALLOCATABLE_VCPUS", "8")
	t.Setenv("WORKER_CPU_OVERCOMMIT_RATIO", "")
	t.Setenv("SLOT_COUNT", "")
	got := resolveCapacity(workerconfig.Load().Capacity)
	if got.CPUOvercommitRatio != 4 || got.NetworkSlots != 32 {
		t.Fatalf("default capacity = %+v, want 4x CPU and 32 slots", got)
	}
}

func TestResolveCapacityDerivesNetworkSlots(t *testing.T) {
	t.Setenv("WORKER_ALLOCATABLE_VCPUS", "8")
	t.Setenv("WORKER_CPU_OVERCOMMIT_RATIO", "4")
	t.Setenv("SLOT_COUNT", "")

	got := resolveCapacity(workerconfig.Load().Capacity)
	if got.NetworkSlots != 32 || got.NetworkSlotsExplicit {
		t.Fatalf("capacity = %+v", got)
	}
}

// No session cap: a big host gets a slot for every vCPU it over-commits.
func TestResolveCapacityHasNoSessionCap(t *testing.T) {
	t.Setenv("WORKER_ALLOCATABLE_VCPUS", "128")
	t.Setenv("WORKER_CPU_OVERCOMMIT_RATIO", "4")
	t.Setenv("SLOT_COUNT", "")

	got := resolveCapacity(workerconfig.Load().Capacity)
	if got.NetworkSlots != 512 {
		t.Fatalf("network slots = %d, want 512", got.NetworkSlots)
	}
}

func TestResolveCapacityHonorsExplicitSlotOverride(t *testing.T) {
	t.Setenv("WORKER_ALLOCATABLE_VCPUS", "8")
	t.Setenv("WORKER_CPU_OVERCOMMIT_RATIO", "4")
	t.Setenv("SLOT_COUNT", "48")

	got := resolveCapacity(workerconfig.Load().Capacity)
	if got.NetworkSlots != 48 || !got.NetworkSlotsExplicit {
		t.Fatalf("capacity = %+v", got)
	}
}
