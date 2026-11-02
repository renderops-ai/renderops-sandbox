package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/exitreason"
	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// countingListener counts the connections the orchestrator accepts.
type countingListener struct {
	net.Listener
	accepted atomic.Int32
}

func (l *countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return conn, err
}

// startOrchestrator serves service's gRPC API on a local port with the
// orchestrator's interceptors and returns its URL.
func startOrchestrator(t *testing.T, service *Service) (string, *countingListener) {
	t.Helper()
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := &countingListener{Listener: inner}
	server := NewGRPCServer(service, testControlToken, testWorkerToken)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return "http://" + listener.Addr().String(), listener
}

func newTestClient(t *testing.T, url, token string) *orchestrator.Client {
	t.Helper()
	client := orchestrator.NewClient(url, token)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// The control plane's calls reach the orchestrator with every field.
func TestClientSandboxCalls(t *testing.T) {
	worker := &fakeWorkerClient{response: plane.CreateResponse{SandboxID: "sandbox-1"}}
	service, store := placedService("", worker)
	url, _ := startOrchestrator(t, service)
	client := newTestClient(t, url, testControlToken)
	ctx := context.Background()

	placement, err := client.Provision(ctx, orchestrator.ProvisionRequest{
		Pool: "default",
		CreateRequest: plane.CreateRequest{
			SandboxID: "sandbox-1", UserID: "user-1", Image: "alpine", BillingModel: "payg",
			Env: map[string]string{"A": "1"}, VCPUs: 2, MemoryMB: 1024, DiskGB: 10, Internet: true,
			IdleTimeoutS: 300, MaxLifetimeS: 3600,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if placement.WorkerID != "worker-1" || placement.Endpoint != "http://worker-1.internal:9876" {
		t.Fatalf("placement = %+v", placement)
	}
	if got := worker.created; got.UserID != "user-1" || got.Env["A"] != "1" || got.VCPUs != 2 || !got.Internet || got.MaxLifetimeS != 3600 || store.request.Pool != "default" {
		t.Fatalf("worker got %+v in pool %q", got, store.request.Pool)
	}

	// The whole placement crosses the wire, state included: callers resume a
	// paused sandbox before using its worker.
	store.placement.State = "paused"
	want := orchestrator.Placement{SandboxID: "sandbox-1", WorkerID: "worker-1", Endpoint: "http://worker-1.internal:9876", State: "paused"}
	if found, err := client.Placement(ctx, "sandbox-1"); err != nil || found != want {
		t.Fatalf("placement = %+v, %v; want %+v", found, err, want)
	}
	store.placement.State = "active"
	if err := client.Pause(ctx, "sandbox-1"); err != nil || worker.paused != "sandbox-1" {
		t.Fatalf("pause = %v, worker paused %q", err, worker.paused)
	}
	store.placement.State = "paused"
	if err := client.Resume(ctx, "sandbox-1"); err != nil || worker.resumed != "sandbox-1" {
		t.Fatalf("resume = %v, worker resumed %q", err, worker.resumed)
	}
	store.placement.State = "active"
	if err := client.Destroy(exitreason.With(ctx, exitreason.Deleted), "sandbox-1"); err != nil {
		t.Fatal(err)
	}
	if worker.destroyed != "sandbox-1" || worker.destroyReason != exitreason.Deleted {
		t.Fatalf("worker destroyed %q for %q", worker.destroyed, worker.destroyReason)
	}
}

// A worker's reports reach the orchestrator with every field.
func TestClientWorkerReports(t *testing.T) {
	service, store := placedService("active", &fakeWorkerClient{})
	url, _ := startOrchestrator(t, service)
	client := newTestClient(t, url, testWorkerToken)
	ctx := context.Background()

	if err := client.RegisterWorker(ctx, orchestrator.WorkerRegistration{
		ID: "worker-1", Endpoint: "http://10.0.2.146:9876", AllocatableVCPUs: 64, AllocatableMemoryMB: 262144,
		AllocatableDiskGB: 1000, MaxSandboxes: 200, SupportedImages: []string{"alpine"},
	}); err != nil {
		t.Fatal(err)
	}
	if got := store.registration; got.ID != "worker-1" || got.MaxSandboxes != 200 || len(got.SupportedImages) != 1 {
		t.Fatalf("registration = %+v", got)
	}
	if err := client.Heartbeat(ctx, "worker-1", plane.Capacity{FreeSlots: 150, MaxSlots: 200, ReservedMemoryMB: 4096}); err != nil {
		t.Fatal(err)
	}
	if got := store.heartbeat; got.FreeSlots != 150 || got.ReservedMemoryMB != 4096 {
		t.Fatalf("heartbeat = %+v", got)
	}
	if err := client.SetWorkerDraining(ctx, "worker-1", true); err != nil || store.drainingID != "worker-1" || !store.draining {
		t.Fatalf("draining = %v, store %q %v", err, store.drainingID, store.draining)
	}
	if err := client.ReportWorkerState(exitreason.With(ctx, exitreason.MaxLifetime), "worker-1", "sandbox-1", "destroyed"); err != nil {
		t.Fatal(err)
	}
	if store.releaseWorker != "worker-1" || store.releaseState != "destroyed" {
		t.Fatalf("released by %q to %q", store.releaseWorker, store.releaseState)
	}
	if err := client.ReportWorkerLost(ctx, "worker-1", "sandbox-2", "VM crashed (out of memory)"); err != nil {
		t.Fatal(err)
	}
	store.workerRows = []orchestrator.PlacedSandbox{{ID: "gone-1", State: "active", UpdatedAt: time.Now().Add(-time.Hour)}}
	reconciled, err := client.ReportInventory(ctx, "worker-1", orchestrator.WorkerInventory{
		Sandboxes: []string{"held-1"}, Complete: true, Lost: []orchestrator.LostSandbox{{ID: "sandbox-3", Reason: "VM exited"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(reconciled.MarkedLost) != 1 || reconciled.MarkedLost[0] != "gone-1" {
		t.Fatalf("marked lost = %v, want the row the worker does not hold", reconciled.MarkedLost)
	}
	if len(store.lostMarks) < 2 || store.lostMarks[0].reason != "VM crashed (out of memory)" || store.lostMarks[1].sandboxID != "sandbox-3" {
		t.Fatalf("lost marks = %+v", store.lostMarks)
	}
}

// The orchestrator's typed outcomes come back as the errors callers act on.
func TestClientErrorsComeBackTyped(t *testing.T) {
	t.Run("no placement", func(t *testing.T) {
		service, store := placedService("active", &fakeWorkerClient{})
		store.placement = orchestrator.Placement{}
		url, _ := startOrchestrator(t, service)
		_, err := newTestClient(t, url, testControlToken).Placement(context.Background(), "sandbox-1")
		if !errors.Is(err, orchestrator.ErrSandboxNotFound) {
			t.Fatalf("err = %v, want ErrSandboxNotFound", err)
		}
	})
	t.Run("no capacity", func(t *testing.T) {
		service, store := placedService("", &fakeWorkerClient{})
		store.reserveErrors = []error{orchestrator.ErrNoCapacity}
		url, _ := startOrchestrator(t, service)
		_, err := newTestClient(t, url, testControlToken).Provision(context.Background(), orchestrator.ProvisionRequest{
			CreateRequest: plane.CreateRequest{SandboxID: "sandbox-1", VCPUs: 1, MemoryMB: 128, DiskGB: 1},
		})
		if !errors.Is(err, orchestrator.ErrNoCapacity) {
			t.Fatalf("err = %v, want ErrNoCapacity", err)
		}
	})
	t.Run("scheduler busy", func(t *testing.T) {
		service, store := placedService("", &fakeWorkerClient{})
		store.err = orchestrator.ErrPlacementBusy
		service.waitForRetry = func(context.Context, time.Duration) error { return nil }
		url, _ := startOrchestrator(t, service)
		_, err := newTestClient(t, url, testControlToken).Provision(context.Background(), orchestrator.ProvisionRequest{
			CreateRequest: plane.CreateRequest{SandboxID: "sandbox-1", VCPUs: 1, MemoryMB: 128, DiskGB: 1},
		})
		if !errors.Is(err, orchestrator.ErrPlacementBusy) {
			t.Fatalf("err = %v, want ErrPlacementBusy", err)
		}
	})
	t.Run("lost", func(t *testing.T) {
		service, _ := placedService("active", &fakeWorkerClient{pauseErr: &plane.LostError{Reason: "VM crashed (out of memory)"}})
		url, _ := startOrchestrator(t, service)
		err := newTestClient(t, url, testControlToken).Pause(context.Background(), "sandbox-1")
		var lost *plane.LostError
		if !errors.As(err, &lost) || lost.Reason != "VM crashed (out of memory)" {
			t.Fatalf("err = %v, want lost with the reason", err)
		}
	})
	t.Run("worker not found", func(t *testing.T) {
		service, store := placedService("active", &fakeWorkerClient{})
		store.err = orchestrator.ErrWorkerNotFound
		url, _ := startOrchestrator(t, service)
		err := newTestClient(t, url, testWorkerToken).Heartbeat(context.Background(), "worker-9", plane.Capacity{})
		if !errors.Is(err, orchestrator.ErrWorkerNotFound) {
			t.Fatalf("err = %v, want ErrWorkerNotFound", err)
		}
	})
	t.Run("invalid state", func(t *testing.T) {
		service, store := placedService("active", &fakeWorkerClient{})
		store.err = orchestrator.ErrInvalidState
		url, _ := startOrchestrator(t, service)
		if err := newTestClient(t, url, testControlToken).Pause(context.Background(), "sandbox-1"); !errors.Is(err, orchestrator.ErrInvalidState) {
			t.Fatalf("err = %v, want ErrInvalidState", err)
		}
	})
	t.Run("the worker no longer has it", func(t *testing.T) {
		service, _ := placedService("active", &fakeWorkerClient{pauseErr: fmt.Errorf("%w: session sandbox-1 not found", plane.ErrSandboxNotFound)})
		url, _ := startOrchestrator(t, service)
		if err := newTestClient(t, url, testControlToken).Pause(context.Background(), "sandbox-1"); !errors.Is(err, orchestrator.ErrSandboxNotFound) {
			t.Fatalf("err = %v, want ErrSandboxNotFound", err)
		}
	})
	t.Run("the other caller's token", func(t *testing.T) {
		service, _ := placedService("active", &fakeWorkerClient{})
		url, _ := startOrchestrator(t, service)
		_, err := newTestClient(t, url, testWorkerToken).Placement(context.Background(), "sandbox-1")
		if err == nil || !strings.Contains(err.Error(), "Unauthenticated") || errors.Is(err, orchestrator.ErrSandboxNotFound) {
			t.Fatalf("err = %v, want refused", err)
		}
	})
}

// Load does not open connections: concurrent calls share one.
func TestClientSharesOneConnection(t *testing.T) {
	service, _ := placedService("active", &fakeWorkerClient{})
	url, listener := startOrchestrator(t, service)
	client := newTestClient(t, url, testControlToken)

	var wg sync.WaitGroup
	errs := make(chan error, 100)
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := client.Placement(context.Background(), "sandbox-1")
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if accepted := listener.accepted.Load(); accepted != 1 {
		t.Fatalf("orchestrator accepted %d connections, want 1", accepted)
	}
}

func TestClientHealth(t *testing.T) {
	service, _ := placedService("active", &fakeWorkerClient{})
	url, _ := startOrchestrator(t, service)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := newTestClient(t, url, testControlToken).Health(ctx); err != nil {
		t.Fatalf("health: %v", err)
	}
}

func TestClosedClientRefusesCalls(t *testing.T) {
	service, _ := placedService("active", &fakeWorkerClient{})
	url, _ := startOrchestrator(t, service)
	client := orchestrator.NewClient(url, testControlToken)
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Placement(context.Background(), "sandbox-1"); err == nil {
		t.Fatal("a call on a closed client succeeded")
	}
}
