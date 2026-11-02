package orchestrator

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	orchestratorv1 "github.com/renderops-ai/renderops-sandbox/shared/rpc/orchestrator/v1"

	"google.golang.org/grpc"
)

// testControlToken is the token these tests' client presents.
const testControlToken = "control-secret"

func newTestClient(t *testing.T, url, token string) *Client {
	t.Helper()
	client := NewClient(url, token)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestClientWithNoOrchestrator(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + listener.Addr().String()
	_ = listener.Close() // nothing listens there now
	client := newTestClient(t, url, testControlToken)

	if _, err := client.Placement(context.Background(), "sandbox-1"); !errors.Is(err, plane.ErrUnreachable) || !strings.HasPrefix(err.Error(), "orchestrator unreachable: ") {
		t.Fatalf("error = %v, want orchestrator unreachable", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := client.Health(ctx); err == nil {
		t.Fatal("health of an orchestrator that is not there succeeded")
	}
	if err := NewClient("10.0.0.180:8090", testControlToken).Destroy(context.Background(), "sandbox-1"); err == nil ||
		!strings.Contains(err.Error(), "invalid orchestrator URL") {
		t.Fatalf("a URL without a scheme: %v", err)
	}
}

// fakeSandboxService records each call's remaining deadline.
type fakeSandboxService struct {
	orchestratorv1.UnimplementedOrchestratorSandboxServiceServer
	mu        sync.Mutex
	deadlines map[string]time.Duration
}

func (f *fakeSandboxService) record(ctx context.Context, method string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if deadline, ok := ctx.Deadline(); ok {
		f.deadlines[method] = time.Until(deadline)
	}
}

func (f *fakeSandboxService) GetPlacement(ctx context.Context, _ *orchestratorv1.GetPlacementRequest) (*orchestratorv1.GetPlacementResponse, error) {
	f.record(ctx, "placement")
	return &orchestratorv1.GetPlacementResponse{Placement: &orchestratorv1.Placement{}}, nil
}

func (f *fakeSandboxService) PauseSandbox(ctx context.Context, _ *orchestratorv1.PauseSandboxRequest) (*orchestratorv1.PauseSandboxResponse, error) {
	f.record(ctx, "pause")
	return &orchestratorv1.PauseSandboxResponse{}, nil
}

// serveSandboxService serves sandboxes on address until the returned stop.
func serveSandboxService(t *testing.T, address string, sandboxes orchestratorv1.OrchestratorSandboxServiceServer) (stop func()) {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	orchestratorv1.RegisterOrchestratorSandboxServiceServer(server, sandboxes)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return server.Stop
}

func freeAddress(t *testing.T) string {
	t.Helper()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := probe.Addr().String()
	_ = probe.Close()
	return address
}

// Pause and resume wait for the worker for minutes; other calls get the
// regular limit.
func TestClientCallsCarryTheirDeadline(t *testing.T) {
	address := freeAddress(t)
	sandboxes := &fakeSandboxService{deadlines: map[string]time.Duration{}}
	serveSandboxService(t, address, sandboxes)
	client := newTestClient(t, "http://"+address, testControlToken)

	if _, err := client.Placement(context.Background(), "sandbox-1"); err != nil {
		t.Fatal(err)
	}
	if err := client.Pause(context.Background(), "sandbox-1"); err != nil {
		t.Fatal(err)
	}
	sandboxes.mu.Lock()
	defer sandboxes.mu.Unlock()
	for method, want := range map[string]time.Duration{"placement": callTimeout, "pause": lifecycleTimeout} {
		if got := sandboxes.deadlines[method]; got > want || got < want-5*time.Second {
			t.Errorf("%s arrived with %v left, want about %v", method, got, want)
		}
	}
}

// An orchestrator that restarts (every deploy) is reachable again within
// seconds: calls made while it was down must not leave the connection
// waiting out a long backoff.
func TestClientReconnectsToARestartedOrchestrator(t *testing.T) {
	address := freeAddress(t)
	stop := serveSandboxService(t, address, &fakeSandboxService{deadlines: map[string]time.Duration{}})
	client := newTestClient(t, "http://"+address, testControlToken)
	placement := func() error {
		_, err := client.Placement(context.Background(), "sandbox-1")
		return err
	}
	if err := placement(); err != nil {
		t.Fatalf("before the restart: %v", err)
	}

	stop()
	for down := time.Now(); time.Since(down) < 3*time.Second; time.Sleep(100 * time.Millisecond) {
		if err := placement(); err == nil {
			t.Fatal("call succeeded while the orchestrator was down")
		} else if !errors.Is(err, plane.ErrUnreachable) {
			t.Fatalf("while down: %v, want unreachable", err)
		}
	}
	serveSandboxService(t, address, &fakeSandboxService{deadlines: map[string]time.Duration{}})

	back := time.Now()
	for placement() != nil {
		if time.Since(back) > 8*time.Second {
			t.Fatal("orchestrator still unreachable 8 s after it came back")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
