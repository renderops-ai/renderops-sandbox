package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/exitreason"
	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	"github.com/renderops-ai/renderops-sandbox/shared/rpc"
	orchestratorv1 "github.com/renderops-ai/renderops-sandbox/shared/rpc/orchestrator/v1"

	"github.com/soheilhy/cmux"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

const (
	testControlToken = "control-secret"
	testWorkerToken  = "worker-secret"
)

// grpcClients serves service's gRPC API in memory with the orchestrator's
// interceptors, so each test also crosses the wire encoding and the token
// check.
func grpcClients(t *testing.T, service *Service) (orchestratorv1.OrchestratorSandboxServiceClient, orchestratorv1.OrchestratorWorkerServiceClient) {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := NewGRPCServer(service, testControlToken, testWorkerToken)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient("passthrough:///orchestrator",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return orchestratorv1.NewOrchestratorSandboxServiceClient(conn), orchestratorv1.NewOrchestratorWorkerServiceClient(conn)
}

func withToken(token string) context.Context {
	return metadata.AppendToOutgoingContext(context.Background(), orchestrator.TokenMetadata, token)
}

func errorReason(err error) (orchestratorv1.OrchestratorErrorReason, string) {
	for _, detail := range status.Convert(err).Details() {
		if orchestratorErr, ok := detail.(*orchestratorv1.OrchestratorError); ok {
			return orchestratorErr.GetReason(), orchestratorErr.GetLostReason()
		}
	}
	return orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_UNSPECIFIED, ""
}

func placedService(state string, worker *fakeWorkerClient) (*Service, *fakeStore) {
	store := &fakeStore{placement: orchestrator.Placement{
		SandboxID: "sandbox-1", WorkerID: "worker-1",
		Endpoint: "http://worker-1.internal:9876", State: state,
	}}
	return NewService(store, time.Minute, WithWorkerClientFactory(func(string) WorkerClient { return worker })), store
}

// Each caller holds its own token, and neither can use the other's API.
func TestGRPCTokensSeparateTheCallers(t *testing.T) {
	service, _ := placedService("active", &fakeWorkerClient{})
	sandboxes, workers := grpcClients(t, service)
	getPlacement := func(ctx context.Context) error {
		_, err := sandboxes.GetPlacement(ctx, &orchestratorv1.GetPlacementRequest{SandboxId: "sandbox-1"})
		return err
	}
	setDraining := func(ctx context.Context) error {
		_, err := workers.SetWorkerDraining(ctx, &orchestratorv1.SetWorkerDrainingRequest{WorkerId: "worker-1", Draining: true})
		return err
	}

	for name, test := range map[string]struct {
		call func(context.Context) error
		ctx  context.Context
		want codes.Code
	}{
		"control plane, control token": {call: getPlacement, ctx: withToken(testControlToken), want: codes.OK},
		"control plane, worker token":  {call: getPlacement, ctx: withToken(testWorkerToken), want: codes.Unauthenticated},
		"control plane, no token":      {call: getPlacement, ctx: context.Background(), want: codes.Unauthenticated},
		"worker, worker token":         {call: setDraining, ctx: withToken(testWorkerToken), want: codes.OK},
		"worker, control token":        {call: setDraining, ctx: withToken(testControlToken), want: codes.Unauthenticated},
		"token sent twice": {
			call: getPlacement,
			ctx:  metadata.AppendToOutgoingContext(withToken(testControlToken), orchestrator.TokenMetadata, testControlToken),
			want: codes.Unauthenticated,
		},
	} {
		if code := status.Code(test.call(test.ctx)); code != test.want {
			t.Errorf("%s: code = %v, want %v", name, code, test.want)
		}
	}
}

func TestGRPCTokenAuthFailsClosed(t *testing.T) {
	handler := func(context.Context, any) (any, error) { return "ok", nil }
	sandboxMethod := &grpc.UnaryServerInfo{FullMethod: orchestratorv1.OrchestratorSandboxService_GetPlacement_FullMethodName}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(orchestrator.TokenMetadata, ""))
	if _, err := TokenAuth("", "")(ctx, nil, sandboxMethod, handler); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("no configured token: %v", err)
	}
	unknown := &grpc.UnaryServerInfo{FullMethod: "/grpc.health.v1.Health/Check"}
	ctx = metadata.NewIncomingContext(context.Background(), metadata.Pairs(orchestrator.TokenMetadata, testControlToken))
	if _, err := TokenAuth(testControlToken, testWorkerToken)(ctx, nil, unknown, handler); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("a method of no known service: %v", err)
	}
}

func TestGRPCProvisionBootsOnThePlacedWorker(t *testing.T) {
	worker := &fakeWorkerClient{response: plane.CreateResponse{SandboxID: "sandbox-1"}}
	service, store := placedService("", worker)
	sandboxes, _ := grpcClients(t, service)

	provisioned, err := sandboxes.ProvisionSandbox(withToken(testControlToken), &orchestratorv1.ProvisionSandboxRequest{
		SandboxId: "sandbox-1", UserId: "user-1", Image: "alpine", Vcpus: 2, MemoryMb: 1024, DiskGb: 10,
		Env: map[string]string{"A": "1"}, IdleTimeoutS: 300, Pool: "default",
	})
	if err != nil {
		t.Fatal(err)
	}
	if placement := provisioned.GetPlacement(); placement.GetWorkerId() != "worker-1" || placement.GetEndpoint() != "http://worker-1.internal:9876" {
		t.Fatalf("placement = %+v", placement)
	}
	created := worker.created
	if created.SandboxID != "sandbox-1" || created.UserID != "user-1" || created.VCPUs != 2 || created.MemoryMB != 1024 ||
		created.DiskGB != 10 || created.Env["A"] != "1" || created.IdleTimeoutS != 300 {
		t.Fatalf("worker got %+v", created)
	}
	if store.request.Pool != "default" || store.updatedState != "active" {
		t.Fatalf("pool %q, state %q", store.request.Pool, store.updatedState)
	}
}

// The outcomes callers act on come back typed.
func TestGRPCErrorsAreTyped(t *testing.T) {
	t.Run("no placement", func(t *testing.T) {
		service, _ := placedService("active", &fakeWorkerClient{})
		service.store.(*fakeStore).placement = orchestrator.Placement{}
		sandboxes, _ := grpcClients(t, service)
		_, err := sandboxes.GetPlacement(withToken(testControlToken), &orchestratorv1.GetPlacementRequest{SandboxId: "sandbox-1"})
		if reason, _ := errorReason(err); status.Code(err) != codes.NotFound || reason != orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_SANDBOX_NOT_FOUND {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no capacity", func(t *testing.T) {
		service, store := placedService("", &fakeWorkerClient{})
		store.reserveErrors = []error{orchestrator.ErrNoCapacity}
		sandboxes, _ := grpcClients(t, service)
		_, err := sandboxes.ProvisionSandbox(withToken(testControlToken), &orchestratorv1.ProvisionSandboxRequest{SandboxId: "sandbox-1", Vcpus: 1, MemoryMb: 128, DiskGb: 1})
		if reason, _ := errorReason(err); status.Code(err) != codes.ResourceExhausted || reason != orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_NO_CAPACITY {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("lost", func(t *testing.T) {
		service, _ := placedService("active", &fakeWorkerClient{pauseErr: &plane.LostError{Reason: "VM crashed (out of memory)"}})
		sandboxes, _ := grpcClients(t, service)
		_, err := sandboxes.PauseSandbox(withToken(testControlToken), &orchestratorv1.PauseSandboxRequest{SandboxId: "sandbox-1"})
		if reason, lostReason := errorReason(err); reason != orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_SANDBOX_LOST || lostReason != "VM crashed (out of memory)" {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("invalid input", func(t *testing.T) {
		service, _ := placedService("active", &fakeWorkerClient{})
		_, workers := grpcClients(t, service)
		_, err := workers.RegisterWorker(withToken(testWorkerToken), &orchestratorv1.RegisterWorkerRequest{WorkerId: "../etc"})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("err = %v, want InvalidArgument", err)
		}
	})
	t.Run("anything else", func(t *testing.T) {
		service, store := placedService("active", &fakeWorkerClient{})
		store.err = errors.New("database unreachable")
		sandboxes, _ := grpcClients(t, service)
		_, err := sandboxes.GetPlacement(withToken(testControlToken), &orchestratorv1.GetPlacementRequest{SandboxId: "sandbox-1"})
		if reason, _ := errorReason(err); status.Code(err) != codes.Internal || reason != orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_UNSPECIFIED {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestGRPCDestroyCarriesTheExitReason(t *testing.T) {
	worker := &fakeWorkerClient{}
	service, store := placedService("active", worker)
	sandboxes, _ := grpcClients(t, service)

	if _, err := sandboxes.DestroySandbox(withToken(testControlToken), &orchestratorv1.DestroySandboxRequest{SandboxId: "sandbox-1", ExitReason: exitreason.Deleted}); err != nil {
		t.Fatal(err)
	}
	if worker.destroyed != "sandbox-1" || worker.destroyReason != exitreason.Deleted || store.releaseState != "destroyed" {
		t.Fatalf("destroyed %q with reason %q, release %q", worker.destroyed, worker.destroyReason, store.releaseState)
	}
	_, err := sandboxes.DestroySandbox(withToken(testControlToken), &orchestratorv1.DestroySandboxRequest{SandboxId: "sandbox-1", ExitReason: "because"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown exit reason: %v", err)
	}
}

// Workers' reports reach the service with every field.
func TestGRPCWorkerReports(t *testing.T) {
	service, store := placedService("active", &fakeWorkerClient{})
	_, workers := grpcClients(t, service)
	ctx := withToken(testWorkerToken)

	if _, err := workers.RegisterWorker(ctx, &orchestratorv1.RegisterWorkerRequest{
		WorkerId: "worker-1", Endpoint: "http://10.0.2.146:9876", Pool: "default",
		AllocatableVcpus: 64, AllocatableMemoryMb: 262144, AllocatableDiskGb: 1000, MaxSandboxes: 200,
		SupportedImages: []string{"alpine"},
	}); err != nil {
		t.Fatal(err)
	}
	if got := store.registration; got.ID != "worker-1" || got.Endpoint != "http://10.0.2.146:9876" || got.MaxSandboxes != 200 || got.AllocatableVCPUs != 64 {
		t.Fatalf("registration = %+v", got)
	}

	if _, err := workers.Heartbeat(ctx, &orchestratorv1.HeartbeatRequest{WorkerId: "worker-1", Capacity: &orchestratorv1.Capacity{
		FreeSlots: 150, MaxSlots: 200, ReservedVcpus: 12, ReservedSandboxes: 50,
	}}); err != nil {
		t.Fatal(err)
	}
	if got := store.heartbeat; store.heartbeatID != "worker-1" || got.FreeSlots != 150 || got.ReservedVCPUs != 12 || got.ReservedSandboxes != 50 {
		t.Fatalf("heartbeat %q = %+v", store.heartbeatID, got)
	}

	if _, err := workers.ReportSandboxState(ctx, &orchestratorv1.ReportSandboxStateRequest{
		WorkerId: "worker-1", SandboxId: "sandbox-1", State: "destroyed", ExitReason: exitreason.MaxLifetime,
	}); err != nil {
		t.Fatal(err)
	}
	if store.releaseWorker != "worker-1" || store.releaseState != "destroyed" {
		t.Fatalf("released by %q to %q", store.releaseWorker, store.releaseState)
	}

	if _, err := workers.ReportInventory(ctx, &orchestratorv1.ReportInventoryRequest{
		WorkerId: "worker-1", Complete: true,
		Lost: []*orchestratorv1.LostSandbox{{SandboxId: "sandbox-2", Reason: "VM crashed (out of memory)"}},
	}); err != nil {
		t.Fatal(err)
	}
	if len(store.lostMarks) != 1 || store.lostMarks[0].sandboxID != "sandbox-2" || store.lostMarks[0].reason != "VM crashed (out of memory)" {
		t.Fatalf("lost marks = %+v", store.lostMarks)
	}
}

// Each call gets the request id the orchestrator logs with: the caller's, or
// a new one.
func TestGRPCRequestID(t *testing.T) {
	var seen string
	handler := func(ctx context.Context, _ any) (any, error) {
		seen = requestIDFromContext(ctx)
		return nil, nil
	}
	info := &grpc.UnaryServerInfo{}
	given := metadata.NewIncomingContext(context.Background(), metadata.Pairs(rpc.RequestIDMetadata, "req-42"))
	if _, _ = RequestID()(given, nil, info, handler); seen != "req-42" {
		t.Fatalf("request id = %q, want the caller's", seen)
	}
	if _, _ = RequestID()(context.Background(), nil, info, handler); len(seen) != 36 {
		t.Fatalf("request id = %q, want a new uuid", seen)
	}
}

// gRPC and the HTTP health check share the orchestrator's one port, as in
// cmd/orchestrator.
func TestGRPCSharesThePortWithHTTP(t *testing.T) {
	service, _ := placedService("active", &fakeWorkerClient{})
	listener := bufconn.Listen(1 << 20)
	multiplexer := cmux.New(listener)
	grpcListener := multiplexer.MatchWithWriters(cmux.HTTP2MatchHeaderFieldSendSettings("content-type", "application/grpc"))
	httpListener := multiplexer.Match(cmux.Any())
	grpcServer := NewGRPCServer(service, testControlToken, testWorkerToken)
	httpServer := &http.Server{Handler: HealthHandler()}
	go func() { _ = grpcServer.Serve(grpcListener) }()
	go func() { _ = httpServer.Serve(httpListener) }()
	go func() { _ = multiplexer.Serve() }()
	t.Cleanup(func() {
		grpcServer.Stop()
		_ = httpServer.Close()
		_ = listener.Close()
	})
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) { return listener.DialContext(ctx) }

	health, err := (&http.Client{Transport: &http.Transport{DialContext: dial}}).Get("http://orchestrator/health")
	if err != nil {
		t.Fatalf("health over the shared port: %v", err)
	}
	_ = health.Body.Close()
	if health.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d", health.StatusCode)
	}

	conn, err := grpc.NewClient("passthrough:///orchestrator",
		grpc.WithContextDialer(func(ctx context.Context, address string) (net.Conn, error) { return dial(ctx, "", address) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	placement, err := orchestratorv1.NewOrchestratorSandboxServiceClient(conn).GetPlacement(withToken(testControlToken), &orchestratorv1.GetPlacementRequest{SandboxId: "sandbox-1"})
	if err != nil || placement.GetPlacement().GetWorkerId() != "worker-1" {
		t.Fatalf("placement over the shared port = %v, %v", placement, err)
	}
}

func TestGRPCMoreTypedErrors(t *testing.T) {
	t.Run("scheduler busy", func(t *testing.T) {
		service, store := placedService("", &fakeWorkerClient{})
		store.err = orchestrator.ErrPlacementBusy
		service.waitForRetry = func(context.Context, time.Duration) error { return nil }
		sandboxes, _ := grpcClients(t, service)
		_, err := sandboxes.ProvisionSandbox(withToken(testControlToken), &orchestratorv1.ProvisionSandboxRequest{SandboxId: "sandbox-1", Vcpus: 1, MemoryMb: 128, DiskGb: 1})
		if reason, _ := errorReason(err); status.Code(err) != codes.Aborted || reason != orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_SCHEDULER_BUSY {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("worker not found", func(t *testing.T) {
		service, store := placedService("active", &fakeWorkerClient{})
		store.err = orchestrator.ErrWorkerNotFound
		_, workers := grpcClients(t, service)
		_, err := workers.Heartbeat(withToken(testWorkerToken), &orchestratorv1.HeartbeatRequest{WorkerId: "worker-9", Capacity: &orchestratorv1.Capacity{}})
		if reason, _ := errorReason(err); status.Code(err) != codes.NotFound || reason != orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_WORKER_NOT_FOUND {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("invalid state", func(t *testing.T) {
		service, store := placedService("active", &fakeWorkerClient{})
		store.err = orchestrator.ErrInvalidState
		sandboxes, _ := grpcClients(t, service)
		_, err := sandboxes.PauseSandbox(withToken(testControlToken), &orchestratorv1.PauseSandboxRequest{SandboxId: "sandbox-1"})
		if reason, _ := errorReason(err); status.Code(err) != codes.FailedPrecondition || reason != orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_INVALID_STATE {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("running sandbox limit", func(t *testing.T) {
		service, store := placedService("", &fakeWorkerClient{})
		store.reserveErrors = []error{fmt.Errorf("%w: 10 running, the limit is 10", orchestrator.ErrSandboxLimit)}
		sandboxes, _ := grpcClients(t, service)
		_, err := sandboxes.ProvisionSandbox(withToken(testControlToken), &orchestratorv1.ProvisionSandboxRequest{SandboxId: "sandbox-1", Vcpus: 1, MemoryMb: 128, DiskGb: 1})
		if reason, _ := errorReason(err); status.Code(err) != codes.ResourceExhausted || reason != orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_SANDBOX_LIMIT {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("heartbeat without capacity", func(t *testing.T) {
		service, _ := placedService("active", &fakeWorkerClient{})
		_, workers := grpcClients(t, service)
		_, err := workers.Heartbeat(withToken(testWorkerToken), &orchestratorv1.HeartbeatRequest{WorkerId: "worker-1"})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("err = %v, want InvalidArgument", err)
		}
	})
}

func TestGRPCResumeReachesThePlacedWorker(t *testing.T) {
	worker := &fakeWorkerClient{}
	service, _ := placedService("paused", worker)
	sandboxes, _ := grpcClients(t, service)
	if _, err := sandboxes.ResumeSandbox(withToken(testControlToken), &orchestratorv1.ResumeSandboxRequest{SandboxId: "sandbox-1"}); err != nil {
		t.Fatal(err)
	}
	if worker.resumed != "sandbox-1" {
		t.Fatalf("worker resumed %q", worker.resumed)
	}
}

// A lost sandbox is reported on its own call with its reason; a state report
// cannot claim "lost".
func TestGRPCLostReports(t *testing.T) {
	service, store := placedService("active", &fakeWorkerClient{})
	_, workers := grpcClients(t, service)
	ctx := withToken(testWorkerToken)

	if _, err := workers.ReportSandboxLost(ctx, &orchestratorv1.ReportSandboxLostRequest{
		WorkerId: "worker-1", SandboxId: "sandbox-1", Reason: "VM crashed (out of memory)",
	}); err != nil {
		t.Fatal(err)
	}
	if len(store.lostMarks) != 1 || store.lostMarks[0].sandboxID != "sandbox-1" || store.lostMarks[0].reason != "VM crashed (out of memory)" {
		t.Fatalf("lost marks = %+v", store.lostMarks)
	}
	_, err := workers.ReportSandboxState(ctx, &orchestratorv1.ReportSandboxStateRequest{WorkerId: "worker-1", SandboxId: "sandbox-1", State: "lost"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("state report of lost: %v, want InvalidArgument", err)
	}
}

func TestGRPCStateReportCarriesTheExitReason(t *testing.T) {
	store := &exitStore{}
	_, workers := grpcClients(t, NewService(store, time.Minute))
	if _, err := workers.ReportSandboxState(withToken(testWorkerToken), &orchestratorv1.ReportSandboxStateRequest{
		WorkerId: "worker-1", SandboxId: "sandbox-1", State: "destroyed", ExitReason: exitreason.PausedExpired,
	}); err != nil {
		t.Fatal(err)
	}
	if store.reason != exitreason.PausedExpired {
		t.Fatalf("store got exit reason %q", store.reason)
	}
}

// The inventory's fields reach the reconcile, and what it marks lost comes
// back.
func TestGRPCInventoryReconciles(t *testing.T) {
	service, store := placedService("active", &fakeWorkerClient{})
	store.workerRows = []orchestrator.PlacedSandbox{{ID: "gone-1", State: "active", UpdatedAt: time.Now().Add(-time.Hour)}}
	_, workers := grpcClients(t, service)

	reconciled, err := workers.ReportInventory(withToken(testWorkerToken), &orchestratorv1.ReportInventoryRequest{
		WorkerId: "worker-1", SandboxIds: []string{"held-1"}, DurableCheckpoints: true, Complete: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reconciled.GetMarkedLostSandboxIds(); len(got) != 1 || got[0] != "gone-1" {
		t.Fatalf("marked lost = %v, want the row the worker does not hold", got)
	}
	if store.listedWorker != "worker-1" {
		t.Fatalf("reconciled worker %q", store.listedWorker)
	}
}

func TestGRPCSetWorkerDraining(t *testing.T) {
	service, store := placedService("active", &fakeWorkerClient{})
	_, workers := grpcClients(t, service)
	for _, draining := range []bool{true, false} {
		if _, err := workers.SetWorkerDraining(withToken(testWorkerToken), &orchestratorv1.SetWorkerDrainingRequest{WorkerId: "worker-1", Draining: draining}); err != nil {
			t.Fatal(err)
		}
		if store.drainingID != "worker-1" || store.draining != draining {
			t.Fatalf("store draining %q = %v, want %v", store.drainingID, store.draining, draining)
		}
	}
}

// A call with no token on a streaming method is refused too (the API has no
// streaming calls yet).
func TestGRPCTokenAuthStream(t *testing.T) {
	info := &grpc.StreamServerInfo{FullMethod: orchestratorv1.OrchestratorWorkerService_ReportInventory_FullMethodName}
	stream := &fakeServerStream{ctx: context.Background()}
	err := TokenAuthStream(testControlToken, testWorkerToken)(nil, stream, info, func(any, grpc.ServerStream) error { return nil })
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("err = %v, want Unauthenticated", err)
	}
}

type fakeServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *fakeServerStream) Context() context.Context { return s.ctx }

func TestGRPCStateReportRejectsAnUnknownExitReason(t *testing.T) {
	store := &exitStore{}
	_, workers := grpcClients(t, NewService(store, time.Minute))
	_, err := workers.ReportSandboxState(withToken(testWorkerToken), &orchestratorv1.ReportSandboxStateRequest{
		WorkerId: "worker-1", SandboxId: "sandbox-1", State: "destroyed", ExitReason: "guessed-oom",
	})
	if status.Code(err) != codes.InvalidArgument || store.releaseState != "" {
		t.Fatalf("err = %v, released %q", err, store.releaseState)
	}
}

func TestHealthHandler(t *testing.T) {
	rec := httptest.NewRecorder()
	HealthHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"role":"orchestrator"`) {
		t.Fatalf("health = %d %s", rec.Code, rec.Body.String())
	}
}
