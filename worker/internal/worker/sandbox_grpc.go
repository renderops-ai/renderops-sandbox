package worker

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/exitreason"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	workerv1 "github.com/renderops-ai/renderops-sandbox/shared/rpc/worker/v1"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/session"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// SandboxGRPCServer serves WorkerSandboxService: it decodes each call, runs
// the worker's sandbox operation (sandbox_ops.go) and maps the outcome.
type SandboxGRPCServer struct {
	workerv1.UnimplementedWorkerSandboxServiceServer
	ops *Server
	ide ideStarter
}

// ideStarter starts a sandbox's browser IDE (ide.Service).
type ideStarter interface {
	Start(ctx context.Context, sandboxID string) (plane.IDEInstance, error)
}

func NewSandboxGRPCServer(ops *Server, ide ideStarter) *SandboxGRPCServer {
	return &SandboxGRPCServer{ops: ops, ide: ide}
}

func (s *SandboxGRPCServer) CreateSandbox(ctx context.Context, request *workerv1.CreateSandboxRequest) (*workerv1.CreateSandboxResponse, error) {
	if err := requireSandboxID(request.GetSandboxId()); err != nil {
		return nil, err
	}
	created, err := s.ops.createSandbox(ctx, plane.CreateRequest{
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
	})
	if err != nil {
		return nil, sandboxStatus(err)
	}
	return &workerv1.CreateSandboxResponse{
		SandboxId: created.SandboxID,
		State:     created.State,
		Image:     created.Image,
		Vcpus:     int32(created.VCPUs),
		MemoryMb:  int32(created.MemoryMB),
		DiskGb:    int32(created.DiskGB),
	}, nil
}

func (s *SandboxGRPCServer) RunCode(ctx context.Context, request *workerv1.RunCodeRequest) (*workerv1.RunCodeResponse, error) {
	if err := requireSandboxID(request.GetSandboxId()); err != nil {
		return nil, err
	}
	result, err := s.ops.runCode(ctx, request.GetSandboxId(), plane.RunRequest{
		Code:     string(request.GetCode()),
		Language: request.GetLanguage(),
		TimeoutS: int(request.GetTimeoutS()),
	})
	if err != nil {
		return nil, sandboxStatus(err)
	}
	return &workerv1.RunCodeResponse{Result: execResultToProto(result)}, nil
}

func (s *SandboxGRPCServer) ExecCommand(ctx context.Context, request *workerv1.ExecCommandRequest) (*workerv1.ExecCommandResponse, error) {
	if err := requireSandboxID(request.GetSandboxId()); err != nil {
		return nil, err
	}
	result, err := s.ops.execCommand(ctx, request.GetSandboxId(), plane.ExecRequest{
		Command:    string(request.GetCommand()),
		TimeoutS:   int(request.GetTimeoutS()),
		ActiveOnly: request.GetActiveOnly(),
		Passive:    request.GetPassive(),
		Quiet:      request.GetQuiet(),
	})
	if err != nil {
		return nil, sandboxStatus(err)
	}
	return &workerv1.ExecCommandResponse{Result: execResultToProto(result)}, nil
}

func (s *SandboxGRPCServer) PauseSandbox(ctx context.Context, request *workerv1.PauseSandboxRequest) (*workerv1.PauseSandboxResponse, error) {
	if err := requireSandboxID(request.GetSandboxId()); err != nil {
		return nil, err
	}
	if err := s.ops.pauseSandbox(ctx, request.GetSandboxId()); err != nil {
		return nil, sandboxStatus(err)
	}
	return &workerv1.PauseSandboxResponse{}, nil
}

func (s *SandboxGRPCServer) ResumeSandbox(ctx context.Context, request *workerv1.ResumeSandboxRequest) (*workerv1.ResumeSandboxResponse, error) {
	if err := requireSandboxID(request.GetSandboxId()); err != nil {
		return nil, err
	}
	resume := func() error { return s.ops.resumeSandbox(ctx, request.GetSandboxId()) }
	if adopt := request.GetAdopt(); adopt != nil {
		adoption := plane.Adoption{
			UserID:           adopt.GetUserId(),
			Image:            adopt.GetImage(),
			BillingModel:     adopt.GetBillingModel(),
			VCPUs:            int(adopt.GetVcpus()),
			MemoryMB:         int(adopt.GetMemoryMb()),
			DiskGB:           int(adopt.GetDiskGb()),
			Internet:         adopt.GetInternet(),
			IdleTimeoutS:     int(adopt.GetIdleTimeoutS()),
			MaxLifetimeS:     int(adopt.GetMaxLifetimeS()),
			FromWorkerID:     adopt.GetFromWorkerId(),
			PausedRetentionS: int(adopt.GetPausedRetentionS()),
		}
		if ms := adopt.GetCreatedAtUnixMs(); ms > 0 {
			adoption.CreatedAt = time.UnixMilli(ms)
		}
		resume = func() error { return s.ops.adoptSandbox(ctx, request.GetSandboxId(), adoption) }
	}
	if err := resume(); err != nil {
		return nil, sandboxStatus(err)
	}
	return &workerv1.ResumeSandboxResponse{}, nil
}

func (s *SandboxGRPCServer) DestroySandbox(ctx context.Context, request *workerv1.DestroySandboxRequest) (*workerv1.DestroySandboxResponse, error) {
	if err := requireSandboxID(request.GetSandboxId()); err != nil {
		return nil, err
	}
	// The reason is a trusted value from an authenticated caller; an absent
	// one leaves the sandbox's exit reason unknown.
	if reason := request.GetExitReason(); reason != "" {
		if !exitreason.Valid(reason) {
			return nil, status.Error(codes.InvalidArgument, "invalid sandbox exit reason")
		}
		ctx = exitreason.With(ctx, reason)
	}
	if err := s.ops.destroySandbox(ctx, request.GetSandboxId()); err != nil {
		return nil, sandboxStatus(err)
	}
	return &workerv1.DestroySandboxResponse{}, nil
}

func (s *SandboxGRPCServer) StartIDE(ctx context.Context, request *workerv1.StartIDERequest) (*workerv1.StartIDEResponse, error) {
	if err := requireSandboxID(request.GetSandboxId()); err != nil {
		return nil, err
	}
	if s.ide == nil {
		return nil, status.Error(codes.Unimplemented, "this worker has no browser IDE")
	}
	instance, err := s.ide.Start(ctx, request.GetSandboxId())
	if err != nil {
		return nil, sandboxStatus(err)
	}
	return &workerv1.StartIDEResponse{Port: uint32(instance.Port), State: instance.State}, nil
}

func (s *SandboxGRPCServer) GrantGitAccess(_ context.Context, request *workerv1.GrantGitAccessRequest) (*workerv1.GrantGitAccessResponse, error) {
	if err := requireSandboxID(request.GetSandboxId()); err != nil {
		return nil, err
	}
	if request.GetExpiresAt() == nil {
		return nil, status.Error(codes.InvalidArgument, "expires_at is required")
	}
	granted, err := s.ops.bindGitAccess(request.GetSandboxId(), plane.GitAccessRequest{
		Repository: request.GetRepository(),
		Token:      request.GetToken(),
		ExpiresAt:  request.GetExpiresAt().AsTime(),
	})
	if err != nil {
		return nil, sandboxStatus(err)
	}
	return &workerv1.GrantGitAccessResponse{
		RemoteUrl: granted.RemoteURL,
		ExpiresAt: timestamppb.New(granted.ExpiresAt),
	}, nil
}

// RevokeGitAccess drops the sandbox's git grant. It is idempotent.
func (s *SandboxGRPCServer) RevokeGitAccess(_ context.Context, request *workerv1.RevokeGitAccessRequest) (*workerv1.RevokeGitAccessResponse, error) {
	if err := requireSandboxID(request.GetSandboxId()); err != nil {
		return nil, err
	}
	s.ops.unbindGitAccess(request.GetSandboxId())
	return &workerv1.RevokeGitAccessResponse{}, nil
}

func (s *SandboxGRPCServer) GrantModelAccess(_ context.Context, request *workerv1.GrantModelAccessRequest) (*workerv1.GrantModelAccessResponse, error) {
	if err := requireSandboxID(request.GetSandboxId()); err != nil {
		return nil, err
	}
	if request.GetExpiresAt() == nil {
		return nil, status.Error(codes.InvalidArgument, "expires_at is required")
	}
	granted, err := s.ops.bindModelAccess(request.GetSandboxId(), plane.ModelAccessRequest{
		Provider:  request.GetProvider(),
		Model:     request.GetModel(),
		Token:     request.GetToken(),
		ExpiresAt: request.GetExpiresAt().AsTime(),
	})
	if err != nil {
		return nil, sandboxStatus(err)
	}
	return &workerv1.GrantModelAccessResponse{
		BaseUrl:   granted.BaseURL,
		ExpiresAt: timestamppb.New(granted.ExpiresAt),
	}, nil
}

// RevokeModelAccess drops the sandbox's model grant. It is idempotent.
func (s *SandboxGRPCServer) RevokeModelAccess(_ context.Context, request *workerv1.RevokeModelAccessRequest) (*workerv1.RevokeModelAccessResponse, error) {
	if err := requireSandboxID(request.GetSandboxId()); err != nil {
		return nil, err
	}
	s.ops.unbindModelAccess(request.GetSandboxId())
	return &workerv1.RevokeModelAccessResponse{}, nil
}

func requireSandboxID(sandboxID string) error {
	if sandboxID == "" {
		return status.Error(codes.InvalidArgument, "sandbox_id is required")
	}
	return nil
}

func execResultToProto(result plane.ExecResult) *workerv1.ExecResult {
	return &workerv1.ExecResult{
		OutputLogsCaptured: result.OutputLogsCaptured,
		Stdout:             []byte(result.Stdout),
		Stderr:             []byte(result.Stderr),
		Duration:           result.Duration,
		GuestDuration:      result.GuestDuration,
		ExitCode:           result.ExitCode,
		TerminationReason:  result.TerminationReason,
	}
}

// sandboxStatus maps an operation's error to a gRPC status. The outcomes a
// caller acts on also carry a WorkerError detail, so the caller never has to
// parse the message.
func sandboxStatus(err error) error {
	var lost *plane.LostError
	switch {
	case errors.As(err, &lost):
		return statusWithReason(codes.FailedPrecondition, err, workerv1.WorkerErrorReason_WORKER_ERROR_REASON_SANDBOX_LOST, lost.Reason)
	case errors.Is(err, plane.ErrNoCapacity):
		return statusWithReason(codes.ResourceExhausted, err, workerv1.WorkerErrorReason_WORKER_ERROR_REASON_NO_CAPACITY, "")
	case errors.Is(err, plane.ErrSandboxNotActive):
		return statusWithReason(codes.FailedPrecondition, err, workerv1.WorkerErrorReason_WORKER_ERROR_REASON_SANDBOX_NOT_ACTIVE, "")
	case errors.Is(err, session.ErrNotFound):
		return statusWithReason(codes.NotFound, err, workerv1.WorkerErrorReason_WORKER_ERROR_REASON_SANDBOX_NOT_FOUND, "")
	case errors.Is(err, errInvalidRequest):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, errReservationConflict):
		return status.Error(codes.Aborted, err.Error())
	case errors.Is(err, errUnsupported):
		return status.Error(codes.Unimplemented, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

func statusWithReason(code codes.Code, err error, reason workerv1.WorkerErrorReason, lostReason string) error {
	detailed, detailErr := status.New(code, err.Error()).WithDetails(&workerv1.WorkerError{Reason: reason, LostReason: lostReason})
	if detailErr != nil {
		// Never expected (the code is not OK and the detail marshals); the
		// caller then has the code alone.
		slog.Error("attach worker error detail failed", "reason", reason.String(), "err", detailErr)
		return status.Error(code, err.Error())
	}
	return detailed.Err()
}
