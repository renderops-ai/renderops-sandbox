package agent

import (
	"context"
	"fmt"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/exitreason"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	"github.com/renderops-ai/renderops-sandbox/shared/rpc"
	workerv1 "github.com/renderops-ai/renderops-sandbox/shared/rpc/worker/v1"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// callTimeout bounds a call that has no longer limit of its own.
const callTimeout = 60 * time.Second

// LifecycleTimeout bounds pause and resume. They snapshot the VM and move its
// memory and disk to or from Blob, which takes minutes for large sandboxes.
const LifecycleTimeout = 10 * time.Minute

// ExecMargin is added to an exec's own timeout for the call that carries it.
// The worker waits for the guest up to the command timeout plus 10s, so the
// worker's answer (or its timeout error) gets back instead of a timeout here.
const ExecMargin = 30 * time.Second

// Client calls one worker's sandbox API over its pool's connection to that
// worker. Get one from Pool.Worker.
type Client struct {
	api workerv1.WorkerSandboxServiceClient
	err error // the worker's endpoint is unusable; every call fails with it
}

// Create boots a sandbox on the worker and returns its id and shape.
func (c *Client) Create(ctx context.Context, req plane.CreateRequest) (plane.CreateResponse, error) {
	created, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*workerv1.CreateSandboxResponse, error) {
		return c.api.CreateSandbox(ctx, &workerv1.CreateSandboxRequest{
			SandboxId:        req.SandboxID,
			UserId:           req.UserID,
			Image:            req.Image,
			BillingModel:     req.BillingModel,
			Env:              req.Env,
			Vcpus:            int32(req.VCPUs),
			MemoryMb:         int32(req.MemoryMB),
			DiskGb:           int32(req.DiskGB),
			Internet:         req.Internet,
			IdleTimeoutS:     int32(req.IdleTimeoutS),
			MaxLifetimeS:     int32(req.MaxLifetimeS),
			PausedRetentionS: int32(req.PausedRetentionS),
		})
	})
	if err != nil {
		return plane.CreateResponse{}, err
	}
	return plane.CreateResponse{
		SandboxID: created.GetSandboxId(),
		State:     created.GetState(),
		Image:     created.GetImage(),
		VCPUs:     int(created.GetVcpus()),
		MemoryMB:  int(created.GetMemoryMb()),
		DiskGB:    int(created.GetDiskGb()),
	}, nil
}

func (c *Client) Run(ctx context.Context, id string, req plane.RunRequest) (plane.ExecResult, error) {
	ran, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*workerv1.RunCodeResponse, error) {
		return c.api.RunCode(ctx, &workerv1.RunCodeRequest{
			SandboxId: id,
			Code:      []byte(req.Code),
			Language:  req.Language,
			TimeoutS:  int32(req.TimeoutS),
		})
	})
	if err != nil {
		return plane.ExecResult{}, err
	}
	return execResultFromProto(ran.GetResult()), nil
}

// Exec runs a shell command. The call is allowed the command's own timeout
// plus ExecMargin, so long commands (agent runs) are not cut off.
func (c *Client) Exec(ctx context.Context, id string, req plane.ExecRequest) (plane.ExecResult, error) {
	executed, err := invoke(ctx, c, execTimeout(req.TimeoutS), func(ctx context.Context) (*workerv1.ExecCommandResponse, error) {
		return c.api.ExecCommand(ctx, &workerv1.ExecCommandRequest{
			SandboxId:  id,
			Command:    []byte(req.Command),
			TimeoutS:   int32(req.TimeoutS),
			ActiveOnly: req.ActiveOnly,
			Passive:    req.Passive,
			Quiet:      req.Quiet,
		})
	})
	if err != nil {
		return plane.ExecResult{}, err
	}
	return execResultFromProto(executed.GetResult()), nil
}

// execTimeout is how long an exec of a command allowed timeoutS seconds may
// take. Without a timeout the worker uses its short default, which the
// regular call timeout already covers.
func execTimeout(timeoutS int) time.Duration {
	return max(callTimeout, time.Duration(timeoutS)*time.Second+ExecMargin)
}

func (c *Client) Pause(ctx context.Context, id string) error {
	_, err := invoke(ctx, c, LifecycleTimeout, func(ctx context.Context) (*workerv1.PauseSandboxResponse, error) {
		return c.api.PauseSandbox(ctx, &workerv1.PauseSandboxRequest{SandboxId: id})
	})
	return err
}

func (c *Client) Resume(ctx context.Context, id string) error {
	_, err := invoke(ctx, c, LifecycleTimeout, func(ctx context.Context) (*workerv1.ResumeSandboxResponse, error) {
		return c.api.ResumeSandbox(ctx, &workerv1.ResumeSandboxRequest{SandboxId: id})
	})
	return err
}

// Adopt resumes a sandbox that was paused on another worker, from its durable
// checkpoint.
func (c *Client) Adopt(ctx context.Context, id string, adoption plane.Adoption) error {
	_, err := invoke(ctx, c, LifecycleTimeout, func(ctx context.Context) (*workerv1.ResumeSandboxResponse, error) {
		return c.api.ResumeSandbox(ctx, &workerv1.ResumeSandboxRequest{SandboxId: id, Adopt: &workerv1.AdoptSandbox{
			UserId:           adoption.UserID,
			Image:            adoption.Image,
			BillingModel:     adoption.BillingModel,
			Vcpus:            int32(adoption.VCPUs),
			MemoryMb:         int32(adoption.MemoryMB),
			DiskGb:           int32(adoption.DiskGB),
			Internet:         adoption.Internet,
			IdleTimeoutS:     int32(adoption.IdleTimeoutS),
			CreatedAtUnixMs:  adoption.CreatedAt.UnixMilli(),
			MaxLifetimeS:     int32(adoption.MaxLifetimeS),
			FromWorkerId:     adoption.FromWorkerID,
			PausedRetentionS: int32(adoption.PausedRetentionS),
		}})
	})
	return err
}

// Destroy removes the sandbox. The exit reason in ctx (exitreason.With) goes
// with it.
func (c *Client) Destroy(ctx context.Context, id string) error {
	_, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*workerv1.DestroySandboxResponse, error) {
		return c.api.DestroySandbox(ctx, &workerv1.DestroySandboxRequest{SandboxId: id, ExitReason: exitreason.From(ctx)})
	})
	return err
}

func (c *Client) StartIDE(ctx context.Context, id string) (plane.IDEInstance, error) {
	started, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*workerv1.StartIDEResponse, error) {
		return c.api.StartIDE(ctx, &workerv1.StartIDERequest{SandboxId: id})
	})
	if err != nil {
		return plane.IDEInstance{}, err
	}
	return plane.IDEInstance{Port: uint16(started.GetPort()), State: started.GetState()}, nil
}

// GrantGitAccess gives the sandbox read-only fetch access to one repository
// through the worker's git proxy. The token stays on the worker.
func (c *Client) GrantGitAccess(ctx context.Context, id string, req plane.GitAccessRequest) (plane.GitAccessResponse, error) {
	granted, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*workerv1.GrantGitAccessResponse, error) {
		return c.api.GrantGitAccess(ctx, &workerv1.GrantGitAccessRequest{
			SandboxId:  id,
			Repository: req.Repository,
			Token:      req.Token,
			ExpiresAt:  timestamppb.New(req.ExpiresAt),
		})
	})
	if err != nil {
		return plane.GitAccessResponse{}, err
	}
	return plane.GitAccessResponse{RemoteURL: granted.GetRemoteUrl(), ExpiresAt: granted.GetExpiresAt().AsTime()}, nil
}

// RevokeGitAccess drops the sandbox's git grant. It is idempotent.
func (c *Client) RevokeGitAccess(ctx context.Context, id string) error {
	_, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*workerv1.RevokeGitAccessResponse, error) {
		return c.api.RevokeGitAccess(ctx, &workerv1.RevokeGitAccessRequest{SandboxId: id})
	})
	return err
}

// GrantModelAccess lets the sandbox call one model through the worker's model
// proxy. The proxy token is not a provider key; the key stays on the control plane.
func (c *Client) GrantModelAccess(ctx context.Context, id string, req plane.ModelAccessRequest) (plane.ModelAccessResponse, error) {
	granted, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*workerv1.GrantModelAccessResponse, error) {
		return c.api.GrantModelAccess(ctx, &workerv1.GrantModelAccessRequest{
			SandboxId: id,
			Provider:  req.Provider,
			Model:     req.Model,
			Token:     req.Token,
			ExpiresAt: timestamppb.New(req.ExpiresAt),
		})
	})
	if err != nil {
		return plane.ModelAccessResponse{}, err
	}
	return plane.ModelAccessResponse{BaseURL: granted.GetBaseUrl(), ExpiresAt: granted.GetExpiresAt().AsTime()}, nil
}

// RevokeModelAccess drops the sandbox's model grant. It is idempotent.
func (c *Client) RevokeModelAccess(ctx context.Context, id string) error {
	_, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*workerv1.RevokeModelAccessResponse, error) {
		return c.api.RevokeModelAccess(ctx, &workerv1.RevokeModelAccessRequest{SandboxId: id})
	})
	return err
}

// invoke runs one call (rpc.Invoke) and turns a failure into the errors
// callers act on (workerError).
func invoke[Response any](ctx context.Context, c *Client, timeout time.Duration, call func(context.Context) (Response, error)) (Response, error) {
	if c.err != nil {
		var zero Response
		return zero, c.err
	}
	return rpc.Invoke(ctx, "agent", timeout, call, workerError)
}

// workerError maps a failed call's status back to the plane errors callers
// act on, by the WorkerError detail the worker attaches. Messages keep the
// worker's text, so "not found" still reads as such.
func workerError(err error) error {
	st := status.Convert(err)
	for _, detail := range st.Details() {
		workerErr, ok := detail.(*workerv1.WorkerError)
		if !ok {
			continue
		}
		switch workerErr.GetReason() {
		case workerv1.WorkerErrorReason_WORKER_ERROR_REASON_NO_CAPACITY:
			return fmt.Errorf("%w: %s", plane.ErrNoCapacity, st.Message())
		case workerv1.WorkerErrorReason_WORKER_ERROR_REASON_SANDBOX_NOT_FOUND:
			return fmt.Errorf("%w: %s", plane.ErrSandboxNotFound, st.Message())
		case workerv1.WorkerErrorReason_WORKER_ERROR_REASON_SANDBOX_NOT_ACTIVE:
			return fmt.Errorf("%w: %s", plane.ErrSandboxNotActive, st.Message())
		case workerv1.WorkerErrorReason_WORKER_ERROR_REASON_SANDBOX_LOST:
			return &plane.LostError{Reason: workerErr.GetLostReason()}
		}
	}
	if st.Code() == codes.Unavailable {
		return fmt.Errorf("agent %w: %s", plane.ErrUnreachable, st.Message())
	}
	return fmt.Errorf("agent %s: %s", st.Code(), st.Message())
}

func execResultFromProto(result *workerv1.ExecResult) plane.ExecResult {
	return plane.ExecResult{
		OutputLogsCaptured: result.GetOutputLogsCaptured(),
		Stdout:             string(result.GetStdout()),
		Stderr:             string(result.GetStderr()),
		Duration:           result.GetDuration(),
		GuestDuration:      result.GetGuestDuration(),
		ExitCode:           result.GetExitCode(),
		TerminationReason:  result.GetTerminationReason(),
	}
}
