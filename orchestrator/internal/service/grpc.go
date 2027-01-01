package service

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/exitreason"
	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	"github.com/renderops-ai/renderops-sandbox/shared/rpc"
	orchestratorv1 "github.com/renderops-ai/renderops-sandbox/shared/rpc/orchestrator/v1"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// The orchestrator's gRPC API (api/orchestrator/v1): two services over the
// same Service, one per kind of caller and token.

// NewGRPCServer is the orchestrator's gRPC server: both services, each call
// checked against its caller's token and given a request id, a panic turned
// into that call's error, and keepalive pings allowed every 10 s (callers
// hold one connection and ping it while idle).
func NewGRPCServer(service *Service, controlToken, workerToken string) *grpc.Server {
	server := grpc.NewServer(
		grpc.ChainUnaryInterceptor(rpc.RecoverUnary(), RequestID(), TokenAuth(controlToken, workerToken)),
		grpc.ChainStreamInterceptor(rpc.RecoverStream(), TokenAuthStream(controlToken, workerToken)),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
	)
	orchestratorv1.RegisterOrchestratorSandboxServiceServer(server, NewSandboxGRPCServer(service))
	orchestratorv1.RegisterOrchestratorWorkerServiceServer(server, NewWorkerGRPCServer(service))
	return server
}

// SandboxGRPCServer serves OrchestratorSandboxService to the control plane.
type SandboxGRPCServer struct {
	orchestratorv1.UnimplementedOrchestratorSandboxServiceServer
	service *Service
}

func NewSandboxGRPCServer(service *Service) *SandboxGRPCServer {
	return &SandboxGRPCServer{service: service}
}

func (s *SandboxGRPCServer) ProvisionSandbox(ctx context.Context, request *orchestratorv1.ProvisionSandboxRequest) (*orchestratorv1.ProvisionSandboxResponse, error) {
	placement, err := s.service.Provision(ctx, orchestrator.ProvisionRequest{
		Pool: request.GetPool(),
		CreateRequest: plane.CreateRequest{
			SandboxID:        request.GetSandboxId(),
			UserID:           request.GetUserId(),
			Image:            request.GetImage(),
			BillingModel:     request.GetBillingModel(),
			Env:              request.GetEnv(),
			VCPUs:            int(request.GetVcpus()),
			MemoryMB:         int(request.GetMemoryMb()),
			DiskGB:           int(request.GetDiskGb()),
			Internet:         request.GetInternet(),
			IdleTimeoutS:     int(request.GetIdleTimeoutS()),
			MaxLifetimeS:     int(request.GetMaxLifetimeS()),
			PausedRetentionS: int(request.GetPausedRetentionS()),
		},
	})
	if err != nil {
		return nil, orchestratorStatus(err)
	}
	return &orchestratorv1.ProvisionSandboxResponse{Placement: placementToProto(placement)}, nil
}

func (s *SandboxGRPCServer) GetPlacement(ctx context.Context, request *orchestratorv1.GetPlacementRequest) (*orchestratorv1.GetPlacementResponse, error) {
	placement, ok, err := s.service.Placement(ctx, request.GetSandboxId())
	if err != nil {
		return nil, orchestratorStatus(err)
	}
	if !ok {
		return nil, orchestratorStatus(fmt.Errorf("%w: sandbox has no placement", orchestrator.ErrSandboxNotFound))
	}
	return &orchestratorv1.GetPlacementResponse{Placement: placementToProto(placement)}, nil
}

func (s *SandboxGRPCServer) PauseSandbox(ctx context.Context, request *orchestratorv1.PauseSandboxRequest) (*orchestratorv1.PauseSandboxResponse, error) {
	if err := s.service.Pause(ctx, request.GetSandboxId()); err != nil {
		return nil, orchestratorStatus(err)
	}
	return &orchestratorv1.PauseSandboxResponse{}, nil
}

func (s *SandboxGRPCServer) ResumeSandbox(ctx context.Context, request *orchestratorv1.ResumeSandboxRequest) (*orchestratorv1.ResumeSandboxResponse, error) {
	if err := s.service.Resume(ctx, request.GetSandboxId()); err != nil {
		return nil, orchestratorStatus(err)
	}
	return &orchestratorv1.ResumeSandboxResponse{}, nil
}

func (s *SandboxGRPCServer) DestroySandbox(ctx context.Context, request *orchestratorv1.DestroySandboxRequest) (*orchestratorv1.DestroySandboxResponse, error) {
	ctx, err := withExitReason(ctx, request.GetExitReason())
	if err != nil {
		return nil, err
	}
	if err := s.service.Destroy(ctx, request.GetSandboxId()); err != nil {
		return nil, orchestratorStatus(err)
	}
	return &orchestratorv1.DestroySandboxResponse{}, nil
}

// WorkerGRPCServer serves OrchestratorWorkerService to workers.
type WorkerGRPCServer struct {
	orchestratorv1.UnimplementedOrchestratorWorkerServiceServer
	service *Service
}

func NewWorkerGRPCServer(service *Service) *WorkerGRPCServer {
	return &WorkerGRPCServer{service: service}
}

func (s *WorkerGRPCServer) RegisterWorker(ctx context.Context, request *orchestratorv1.RegisterWorkerRequest) (*orchestratorv1.RegisterWorkerResponse, error) {
	if err := s.service.RegisterWorker(ctx, orchestrator.WorkerRegistration{
		ID:                  request.GetWorkerId(),
		Endpoint:            request.GetEndpoint(),
		Pool:                request.GetPool(),
		AllocatableVCPUs:    int(request.GetAllocatableVcpus()),
		AllocatableMemoryMB: int(request.GetAllocatableMemoryMb()),
		AllocatableDiskGB:   int(request.GetAllocatableDiskGb()),
		MaxSandboxes:        int(request.GetMaxSandboxes()),
		SupportedImages:     request.GetSupportedImages(),
		RuntimeClass:        request.GetRuntimeClass(),
		CheckpointStore:     request.GetCheckpointStore(),
	}); err != nil {
		return nil, orchestratorStatus(err)
	}
	return &orchestratorv1.RegisterWorkerResponse{}, nil
}

func (s *WorkerGRPCServer) Heartbeat(ctx context.Context, request *orchestratorv1.HeartbeatRequest) (*orchestratorv1.HeartbeatResponse, error) {
	capacity := request.GetCapacity()
	if capacity == nil {
		return nil, status.Error(codes.InvalidArgument, "capacity is required")
	}
	if err := s.service.Heartbeat(ctx, request.GetWorkerId(), plane.Capacity{
		FreeSlots:           int(capacity.GetFreeSlots()),
		MaxSlots:            int(capacity.GetMaxSlots()),
		AllocatableVCPUs:    int(capacity.GetAllocatableVcpus()),
		AllocatableMemoryMB: int(capacity.GetAllocatableMemoryMb()),
		AllocatableDiskGB:   int(capacity.GetAllocatableDiskGb()),
		ReservedVCPUs:       int(capacity.GetReservedVcpus()),
		ReservedMemoryMB:    int(capacity.GetReservedMemoryMb()),
		ReservedDiskGB:      int(capacity.GetReservedDiskGb()),
		ReservedSandboxes:   int(capacity.GetReservedSandboxes()),
	}); err != nil {
		return nil, orchestratorStatus(err)
	}
	return &orchestratorv1.HeartbeatResponse{}, nil
}

func (s *WorkerGRPCServer) SetWorkerDraining(ctx context.Context, request *orchestratorv1.SetWorkerDrainingRequest) (*orchestratorv1.SetWorkerDrainingResponse, error) {
	if err := s.service.SetWorkerDraining(ctx, request.GetWorkerId(), request.GetDraining()); err != nil {
		return nil, orchestratorStatus(err)
	}
	return &orchestratorv1.SetWorkerDrainingResponse{}, nil
}

func (s *WorkerGRPCServer) ReportSandboxState(ctx context.Context, request *orchestratorv1.ReportSandboxStateRequest) (*orchestratorv1.ReportSandboxStateResponse, error) {
	ctx, err := withExitReason(ctx, request.GetExitReason())
	if err != nil {
		return nil, err
	}
	if err := s.service.ReportWorkerState(ctx, request.GetWorkerId(), request.GetSandboxId(), request.GetState()); err != nil {
		return nil, orchestratorStatus(err)
	}
	return &orchestratorv1.ReportSandboxStateResponse{}, nil
}

func (s *WorkerGRPCServer) ReportSandboxLost(ctx context.Context, request *orchestratorv1.ReportSandboxLostRequest) (*orchestratorv1.ReportSandboxLostResponse, error) {
	if err := s.service.ReportWorkerLost(ctx, request.GetWorkerId(), request.GetSandboxId(), request.GetReason()); err != nil {
		return nil, orchestratorStatus(err)
	}
	return &orchestratorv1.ReportSandboxLostResponse{}, nil
}

func (s *WorkerGRPCServer) ReportInventory(ctx context.Context, request *orchestratorv1.ReportInventoryRequest) (*orchestratorv1.ReportInventoryResponse, error) {
	lost := make([]orchestrator.LostSandbox, 0, len(request.GetLost()))
	for _, sandbox := range request.GetLost() {
		lost = append(lost, orchestrator.LostSandbox{ID: sandbox.GetSandboxId(), Reason: sandbox.GetReason()})
	}
	result, err := s.service.ReconcileWorker(ctx, request.GetWorkerId(), orchestrator.WorkerInventory{
		Sandboxes:          request.GetSandboxIds(),
		Lost:               lost,
		DurableCheckpoints: request.GetDurableCheckpoints(),
		Complete:           request.GetComplete(),
	})
	if err != nil {
		return nil, orchestratorStatus(err)
	}
	return &orchestratorv1.ReportInventoryResponse{
		MarkedLostSandboxIds: result.MarkedLost,
		ReleasedSandboxIds:   result.Released,
	}, nil
}

// TokenAuth checks each call's token against its service's: the control
// token for OrchestratorSandboxService, the worker token for
// OrchestratorWorkerService, so neither caller can use the other's API. It
// fails closed: an unknown service, an empty configured token or a token sent
// twice admits nothing.
func TokenAuth(controlToken, workerToken string) grpc.UnaryServerInterceptor {
	tokens := serviceTokens(controlToken, workerToken)
	return func(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if !tokens.admit(ctx, info.FullMethod) {
			return nil, status.Error(codes.Unauthenticated, "invalid or missing orchestrator token")
		}
		return handler(ctx, request)
	}
}

// TokenAuthStream is TokenAuth for streaming calls; the API has none yet, and
// one added later is checked the same way.
func TokenAuthStream(controlToken, workerToken string) grpc.StreamServerInterceptor {
	tokens := serviceTokens(controlToken, workerToken)
	return func(service any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !tokens.admit(stream.Context(), info.FullMethod) {
			return status.Error(codes.Unauthenticated, "invalid or missing orchestrator token")
		}
		return handler(service, stream)
	}
}

// serviceTokenMap holds the token each service's methods require, by method
// path prefix.
type serviceTokenMap map[string]string

func serviceTokens(controlToken, workerToken string) serviceTokenMap {
	return serviceTokenMap{
		"/" + orchestratorv1.OrchestratorSandboxService_ServiceDesc.ServiceName + "/": controlToken,
		"/" + orchestratorv1.OrchestratorWorkerService_ServiceDesc.ServiceName + "/":  workerToken,
	}
}

func (tokens serviceTokenMap) admit(ctx context.Context, method string) bool {
	var want string
	for prefix, token := range tokens {
		if strings.HasPrefix(method, prefix) {
			want = token
		}
	}
	presented := metadata.ValueFromIncomingContext(ctx, orchestrator.TokenMetadata)
	return want != "" && len(presented) == 1 && subtle.ConstantTimeCompare([]byte(presented[0]), []byte(want)) == 1
}

type requestIDContextKey struct{}

// requestIDFromContext is the call's request id (RequestID), for its logs.
func requestIDFromContext(ctx context.Context) string {
	requestID, _ := ctx.Value(requestIDContextKey{}).(string)
	return requestID
}

// RequestID gives each call the request id the orchestrator logs: the
// caller's x-request-id metadata, or a new one.
func RequestID() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, request any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		requestID := ""
		if values := metadata.ValueFromIncomingContext(ctx, rpc.RequestIDMetadata); len(values) == 1 {
			requestID = strings.TrimSpace(values[0])
		}
		if requestID == "" || len(requestID) > 128 {
			requestID = uuid.NewString()
		}
		return handler(context.WithValue(ctx, requestIDContextKey{}, requestID), request)
	}
}

// withExitReason puts a caller's exit reason in ctx. The reason is a trusted
// value from an authenticated caller; an empty one leaves it unknown.
func withExitReason(ctx context.Context, reason string) (context.Context, error) {
	if reason == "" {
		return ctx, nil
	}
	if !exitreason.Valid(reason) {
		return nil, status.Error(codes.InvalidArgument, "invalid sandbox exit reason")
	}
	return exitreason.With(ctx, reason), nil
}

func placementToProto(placement orchestrator.Placement) *orchestratorv1.Placement {
	return &orchestratorv1.Placement{
		SandboxId: placement.SandboxID,
		WorkerId:  placement.WorkerID,
		Endpoint:  placement.Endpoint,
		State:     placement.State,
	}
}

// orchestratorStatus maps a Service error to a gRPC status. The outcomes a
// caller acts on also carry an OrchestratorError detail, so the caller never
// has to parse the message.
func orchestratorStatus(err error) error {
	var lost *plane.LostError
	switch {
	case errors.As(err, &lost):
		return statusWithReason(codes.FailedPrecondition, err, orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_SANDBOX_LOST, lost.Reason)
	case errors.Is(err, orchestrator.ErrNoCapacity):
		return statusWithReason(codes.ResourceExhausted, err, orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_NO_CAPACITY, "")
	case errors.Is(err, orchestrator.ErrPlacementBusy):
		return statusWithReason(codes.Aborted, err, orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_SCHEDULER_BUSY, "")
	case errors.Is(err, orchestrator.ErrWorkerNotFound):
		return statusWithReason(codes.NotFound, err, orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_WORKER_NOT_FOUND, "")
	case errors.Is(err, orchestrator.ErrSandboxNotFound):
		return statusWithReason(codes.NotFound, err, orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_SANDBOX_NOT_FOUND, "")
	case errors.Is(err, orchestrator.ErrInvalidState):
		return statusWithReason(codes.FailedPrecondition, err, orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_INVALID_STATE, "")
	case errors.Is(err, orchestrator.ErrSandboxLimit):
		return statusWithReason(codes.ResourceExhausted, err, orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_SANDBOX_LIMIT, "")
	// The worker's own typed outcomes, passed through from a pause or resume.
	case errors.Is(err, plane.ErrNoCapacity):
		return statusWithReason(codes.ResourceExhausted, err, orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_NO_CAPACITY, "")
	case errors.Is(err, plane.ErrSandboxNotFound):
		return statusWithReason(codes.NotFound, err, orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_SANDBOX_NOT_FOUND, "")
	case errors.Is(err, plane.ErrSandboxNotActive):
		return statusWithReason(codes.FailedPrecondition, err, orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_INVALID_STATE, "")
	case isInvalidRequest(err):
		return status.Error(codes.InvalidArgument, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

func statusWithReason(code codes.Code, err error, reason orchestratorv1.OrchestratorErrorReason, lostReason string) error {
	detailed, detailErr := status.New(code, err.Error()).WithDetails(&orchestratorv1.OrchestratorError{Reason: reason, LostReason: lostReason})
	if detailErr != nil {
		// Never expected (the code is not OK and the detail marshals); the
		// caller then has the code alone.
		slog.Error("attach orchestrator error detail failed", "reason", reason.String(), "err", detailErr)
		return status.Error(code, err.Error())
	}
	return detailed.Err()
}

// isInvalidRequest reports a Service validation error. Those are untyped;
// their wording marks them.
func isInvalidRequest(err error) bool {
	message := err.Error()
	return strings.Contains(message, "invalid") ||
		strings.Contains(message, "required") ||
		strings.Contains(message, "must be")
}
