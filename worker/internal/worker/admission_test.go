package worker

import (
	"errors"
	"sync"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

func TestAdmissionAtomicallyRejectsBeyondCapacity(t *testing.T) {
	admission := NewAdmission(2, 1024, 10, 10, 1, 1)
	requests := []plane.CreateRequest{
		{SandboxID: "a", VCPUs: 1, MemoryMB: 512, DiskGB: 5},
		{SandboxID: "b", VCPUs: 1, MemoryMB: 512, DiskGB: 5},
		{SandboxID: "c", VCPUs: 1, MemoryMB: 512, DiskGB: 5},
	}

	var wg sync.WaitGroup
	results := make(chan error, len(requests))
	for _, request := range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- admission.ReserveCreate(request)
		}()
	}
	wg.Wait()
	close(results)

	accepted := 0
	rejected := 0
	for err := range results {
		switch {
		case err == nil:
			accepted++
		case errors.Is(err, plane.ErrNoCapacity):
			rejected++
		default:
			t.Fatalf("unexpected admission error: %v", err)
		}
	}
	if accepted != 2 || rejected != 1 {
		t.Fatalf("accepted=%d rejected=%d", accepted, rejected)
	}
}

func TestAdmissionPauseRetainsDiskAndReleasesCompute(t *testing.T) {
	admission := NewAdmission(2, 1024, 10, 10, 1, 1)
	request := plane.CreateRequest{SandboxID: "sandbox-1", VCPUs: 2, MemoryMB: 1024, DiskGB: 10}
	if err := admission.ReserveCreate(request); err != nil {
		t.Fatal(err)
	}

	admission.MarkPaused(request.SandboxID)
	capacity := admission.Capacity()
	if capacity.ReservedVCPUs != 0 || capacity.ReservedMemoryMB != 0 {
		t.Fatalf("paused compute still reserved: %+v", capacity)
	}
	if capacity.ReservedDiskGB != 10 || capacity.ReservedSandboxes != 1 {
		t.Fatalf("paused durable resources were released: %+v", capacity)
	}

	if err := admission.ReserveResume(request.SandboxID); err != nil {
		t.Fatal(err)
	}
	capacity = admission.Capacity()
	if capacity.ReservedVCPUs != 2 || capacity.ReservedMemoryMB != 1024 {
		t.Fatalf("resume did not restore compute reservation: %+v", capacity)
	}
}

func TestAdmissionAppliesCPUOvercommitOnly(t *testing.T) {
	admission := NewAdmission(2, 1024, 10, 10, 4, 1)
	for i := 0; i < 8; i++ {
		request := plane.CreateRequest{
			SandboxID: string(rune('a' + i)), VCPUs: 1, MemoryMB: 128, DiskGB: 1,
		}
		if err := admission.ReserveCreate(request); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if err := admission.ReserveCreate(plane.CreateRequest{
		SandboxID: "overflow", VCPUs: 1, MemoryMB: 1, DiskGB: 1,
	}); !errors.Is(err, plane.ErrNoCapacity) {
		t.Fatalf("overflow error=%v", err)
	}
}

// Slots bound running sandboxes only: a paused sandbox frees its slot, and
// resuming it needs one again.
func TestAdmissionSlotsCountOnlyRunningSandboxes(t *testing.T) {
	admission := NewAdmission(8, 8192, 100, 2, 1, 1)
	req := func(id string) plane.CreateRequest {
		return plane.CreateRequest{SandboxID: id, VCPUs: 1, MemoryMB: 256, DiskGB: 1}
	}
	for _, id := range []string{"a", "b"} {
		if err := admission.ReserveCreate(req(id)); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	if err := admission.ReserveCreate(req("c")); !errors.Is(err, plane.ErrNoCapacity) {
		t.Fatalf("third running sandbox on two slots = %v, want no capacity", err)
	}
	admission.MarkPaused("a")
	if err := admission.ReserveCreate(req("c")); err != nil {
		t.Fatalf("create after a pause freed a slot: %v", err)
	}
	if err := admission.ReserveResume("a"); !errors.Is(err, plane.ErrNoCapacity) {
		t.Fatalf("resume with no free slot = %v, want no capacity", err)
	}
	admission.Release("b")
	if err := admission.ReserveResume("a"); err != nil {
		t.Fatalf("resume once a slot is free: %v", err)
	}
	if c := admission.Capacity(); c.FreeSlots != 0 || c.ReservedSandboxes != 2 {
		t.Fatalf("capacity = %+v", c)
	}
}
