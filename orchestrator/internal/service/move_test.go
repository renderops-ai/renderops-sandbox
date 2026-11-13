package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// moveService has a paused sandbox on worker-a, whose worker is unavailable
// (ReserveResume finds no capacity), and a worker client per endpoint.
func moveService(store *fakeStore) (*Service, map[string]*fakeWorkerClient) {
	store.placement = orchestrator.Placement{SandboxID: "sandbox-1", WorkerID: "worker-a", Endpoint: "http://worker-a", State: "paused"}
	store.err = nil
	clients := map[string]*fakeWorkerClient{"http://worker-a": {}, "http://worker-b": {}}
	svc := NewService(&noResumeStore{store}, 30*time.Second, WithWorkerClientFactory(func(endpoint string) WorkerClient {
		return clients[endpoint]
	}))
	return svc, clients
}

// noResumeStore: the sandbox's own worker can't take the resume.
type noResumeStore struct{ *fakeStore }

func (s *noResumeStore) ReserveResume(context.Context, string, string, orchestrator.PlacementPolicy, time.Time) error {
	return orchestrator.ErrNoCapacity
}

func TestResumeMovesSandboxOffAnUnavailableWorker(t *testing.T) {
	store := &fakeStore{
		moveTarget: orchestrator.Placement{SandboxID: "sandbox-1", WorkerID: "worker-b", Endpoint: "http://worker-b", State: "resuming"},
		adoption:   plane.Adoption{UserID: "user-1", Image: "agents", VCPUs: 2, MemoryMB: 4096, DiskGB: 10},
	}
	svc, clients := moveService(store)

	if err := svc.Resume(context.Background(), "sandbox-1"); err != nil {
		t.Fatal(err)
	}
	if store.moveFrom != "worker-a" {
		t.Fatalf("moved from %q, want worker-a", store.moveFrom)
	}
	adopted := clients["http://worker-b"].adopted
	if adopted == nil || adopted.FromWorkerID != "worker-a" || adopted.UserID != "user-1" || adopted.Image != "agents" {
		t.Fatalf("worker-b adoption = %+v", adopted)
	}
	if clients["http://worker-a"].resumed != "" {
		t.Fatal("the unavailable worker was asked to resume")
	}
	if store.updatedState != "active" || len(store.updatedFrom) != 1 || store.updatedFrom[0] != "resuming" {
		t.Fatalf("placement update = %v -> %q, want resuming -> active", store.updatedFrom, store.updatedState)
	}
	if store.moveCanceled {
		t.Fatal("a successful move was cancelled")
	}
}

func TestResumeWithNoCompatibleWorkerStaysPaused(t *testing.T) {
	store := &fakeStore{} // ReserveMove finds no worker
	svc, clients := moveService(store)

	err := svc.Resume(context.Background(), "sandbox-1")
	if !errors.Is(err, orchestrator.ErrNoCapacity) {
		t.Fatalf("resume = %v, want ErrNoCapacity", err)
	}
	if clients["http://worker-b"].resumed != "" || store.updatedState != "" {
		t.Fatal("a sandbox with nowhere to go was touched")
	}
}

func TestFailedMoveReturnsSandboxToItsWorker(t *testing.T) {
	store := &fakeStore{
		moveTarget: orchestrator.Placement{SandboxID: "sandbox-1", WorkerID: "worker-b", Endpoint: "http://worker-b", State: "resuming"},
	}
	svc, clients := moveService(store)
	clients["http://worker-b"].resumeErr = errors.New("rootfs not on this worker")
	clients["http://worker-b"].pauseErr = plane.ErrSandboxNotFound // it kept nothing

	err := svc.Resume(context.Background(), "sandbox-1")
	if !errors.Is(err, orchestrator.ErrNoCapacity) {
		t.Fatalf("resume = %v, want ErrNoCapacity like before moves", err)
	}
	if clients["http://worker-b"].paused != "sandbox-1" {
		t.Fatal("the new worker was not asked to stop what it may have started")
	}
	if !store.moveCanceled || store.cancelMoveTo != "worker-b" {
		t.Fatalf("move cancelled = %v (to %q), want the sandbox back on worker-a", store.moveCanceled, store.cancelMoveTo)
	}
}

func TestFailedMoveCleanupKeepsTheReservation(t *testing.T) {
	store := &fakeStore{
		moveTarget: orchestrator.Placement{SandboxID: "sandbox-1", WorkerID: "worker-b", Endpoint: "http://worker-b", State: "resuming"},
	}
	svc, clients := moveService(store)
	clients["http://worker-b"].resumeErr = errors.New("deadline exceeded")
	clients["http://worker-b"].pauseErr = errors.New("unreachable")

	if err := svc.Resume(context.Background(), "sandbox-1"); err == nil {
		t.Fatal("resume succeeded")
	}
	// A VM may be running there: the row must not go back to worker-a, where a
	// second copy could then start.
	if store.moveCanceled {
		t.Fatal("the move was cancelled although the new worker may run the sandbox")
	}
}

// Resuming on the sandbox's own worker sends the adoption too, so a worker
// that no longer holds the sandbox restores it from its checkpoint.
func TestResumeOnOwnWorkerSendsTheAdoption(t *testing.T) {
	store := &fakeStore{
		placement: orchestrator.Placement{SandboxID: "sandbox-1", WorkerID: "worker-a", Endpoint: "http://worker-a", State: "paused"},
		adoption:  plane.Adoption{UserID: "user-1", Image: "alpine", VCPUs: 1, MemoryMB: 1024, DiskGB: 10},
	}
	client := &fakeWorkerClient{}
	svc := NewService(store, 30*time.Second, WithWorkerClientFactory(func(string) WorkerClient { return client }))

	if err := svc.Resume(context.Background(), "sandbox-1"); err != nil {
		t.Fatal(err)
	}
	if client.adopted == nil || client.adopted.UserID != "user-1" || client.adopted.FromWorkerID != "" {
		t.Fatalf("adoption = %+v, want the sandbox's own, not a move", client.adopted)
	}
}

func TestReconcileReleasesSandboxesThatMoved(t *testing.T) {
	moved := "8a7f5c1e-1111-4a2b-9c3d-000000000001"
	kept := "8a7f5c1e-1111-4a2b-9c3d-000000000002"
	store := &fakeStore{movedAway: []string{moved}}
	svc := NewService(store, 30*time.Second)

	result, err := svc.ReconcileWorker(context.Background(), "worker-a", orchestrator.WorkerInventory{
		Sandboxes: []string{" " + moved + " ", kept, "not-a-uuid"},
		Complete:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Released) != 1 || result.Released[0] != moved {
		t.Fatalf("released = %v, want [%s]", result.Released, moved)
	}
	if len(store.movedAsked) != 2 {
		t.Fatalf("asked about %v, want the two valid ids", store.movedAsked)
	}
}

// A worker that no longer holds the sandbox and can't adopt it has nothing to
// pause: the sandbox goes back to paused instead of staying "resuming" until
// it's taken for lost.
func TestFailedAdoptOnOwnWorkerReturnsToPaused(t *testing.T) {
	store := &fakeStore{
		placement: orchestrator.Placement{SandboxID: "sandbox-1", WorkerID: "worker-a", Endpoint: "http://worker-a", State: "paused"},
	}
	client := &fakeWorkerClient{resumeErr: errors.New("read checkpoint: blob unavailable"), pauseErr: plane.ErrSandboxNotFound}
	svc := NewService(store, 30*time.Second, WithWorkerClientFactory(func(string) WorkerClient { return client }))

	if err := svc.Resume(context.Background(), "sandbox-1"); err == nil {
		t.Fatal("resume succeeded")
	}
	if !store.resumeCanceled {
		t.Fatal("the reservation stayed: the sandbox would be marked lost")
	}
}
