package worker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/shared/agent"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	workerv1 "github.com/renderops-ai/renderops-sandbox/shared/rpc/worker/v1"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/session"

	"google.golang.org/grpc"
)

// lostSessionService is a session service whose sandbox's VM died.
type lostSessionService struct {
	fakeSessionService
	reason string
}

func (s *lostSessionService) Pause(_ context.Context, id string) error {
	return fmt.Errorf("snapshot for pause: %w", &plane.LostError{Reason: s.reason})
}

func (s *lostSessionService) LostReason(string) (string, bool) { return s.reason, true }

// startSandboxWorker serves ops' gRPC API on a local port, with the worker's
// token check, and returns the worker's endpoint URL.
func startSandboxWorker(t *testing.T, ops *Server) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.UnaryInterceptor(UnaryTokenAuth(testWorkerToken)))
	workerv1.RegisterWorkerSandboxServiceServer(server, NewSandboxGRPCServer(ops, nil))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return "http://" + listener.Addr().String()
}

func agentClient(t *testing.T, endpoint string) *agent.Client {
	t.Helper()
	workers := agent.NewPool(testWorkerToken)
	t.Cleanup(func() { _ = workers.Close() })
	return workers.Worker(endpoint)
}

// A pause or resume of a lost sandbox reaches the control plane as a typed
// lost error with the reason, not "operation_failed ... not found".
func TestLostSandboxCrossesTheWireTyped(t *testing.T) {
	svc := &lostSessionService{reason: "VM crashed (out of memory)"}
	client := agentClient(t, startSandboxWorker(t, NewServer(svc, testWorkerToken)))

	for name, call := range map[string]func() error{
		"pause":  func() error { return client.Pause(context.Background(), "sandbox-1") },
		"resume": func() error { return client.Resume(context.Background(), "sandbox-1") },
	} {
		err := call()
		var lost *plane.LostError
		if !errors.As(err, &lost) || lost.Reason != "VM crashed (out of memory)" {
			t.Fatalf("%s error = %v, want lost with the reason", name, err)
		}
	}
}

// Destroying a sandbox the worker no longer has reads as not found, which the
// orchestrator takes as already done.
func TestMissingSandboxCrossesTheWireTyped(t *testing.T) {
	svc := &destroyRecorder{err: fmt.Errorf("session sandbox-1 %w", session.ErrNotFound)}
	client := agentClient(t, startSandboxWorker(t, NewServer(svc, testWorkerToken)))

	err := client.Destroy(context.Background(), "sandbox-1")
	if !errors.Is(err, plane.ErrSandboxNotFound) {
		t.Fatalf("destroy error = %v, want ErrSandboxNotFound", err)
	}
}
