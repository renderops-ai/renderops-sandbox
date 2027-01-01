package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/exitreason"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	"github.com/renderops-ai/renderops-sandbox/shared/rpc"
	orchestratorv1 "github.com/renderops-ai/renderops-sandbox/shared/rpc/orchestrator/v1"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/status"
)

const (
	// callTimeout bounds a call that has no longer limit of its own.
	callTimeout = 90 * time.Second
	// lifecycleTimeout bounds pause and resume: longer than the orchestrator's
	// own wait on the worker (agent.LifecycleTimeout, 10m), so the worker's
	// answer or error gets back to the caller instead of a timeout here.
	lifecycleTimeout = 11 * time.Minute
)

// Client is how the control plane, the preview gateway and workers reach the
// orchestrator: its gRPC API over one long-lived connection, shared by every
// call. Close it when done.
type Client struct {
	conn      *grpc.ClientConn
	sandboxes orchestratorv1.OrchestratorSandboxServiceClient
	workers   orchestratorv1.OrchestratorWorkerServiceClient
	err       error // the orchestrator's URL is unusable; every call fails with it
}

// NewClient returns a client for the orchestrator at base (http://host:port),
// presenting token on every call: the control token or the worker token,
// whichever API the caller uses. It connects on first use.
func NewClient(base, token string) *Client {
	base, token = strings.TrimSpace(base), strings.TrimSpace(token)
	address, err := orchestratorAddress(base)
	if err != nil {
		return &Client{err: err}
	}
	conn, err := grpc.NewClient(address, rpc.DialOptions(TokenMetadata, token)...)
	if err != nil {
		return &Client{err: fmt.Errorf("create orchestrator connection %s: %w", address, err)}
	}
	return &Client{
		conn:      conn,
		sandboxes: orchestratorv1.NewOrchestratorSandboxServiceClient(conn),
		workers:   orchestratorv1.NewOrchestratorWorkerServiceClient(conn),
	}
}

// Close closes the connection.
func (c *Client) Close() error {
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// Health reports whether the orchestrator accepts a connection.
func (c *Client) Health(ctx context.Context) error {
	if c.err != nil {
		return c.err
	}
	c.conn.Connect()
	for state := c.conn.GetState(); state != connectivity.Ready; state = c.conn.GetState() {
		if !c.conn.WaitForStateChange(ctx, state) {
			return fmt.Errorf("orchestrator unreachable: %w", ctx.Err())
		}
	}
	return nil
}

func (c *Client) Provision(ctx context.Context, request ProvisionRequest) (Placement, error) {
	provisioned, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*orchestratorv1.ProvisionSandboxResponse, error) {
		return c.sandboxes.ProvisionSandbox(ctx, &orchestratorv1.ProvisionSandboxRequest{
			SandboxId:        request.SandboxID,
			UserId:           request.UserID,
			Image:            request.Image,
			BillingModel:     request.BillingModel,
			Env:              request.Env,
			Vcpus:            int32(request.VCPUs),
			MemoryMb:         int32(request.MemoryMB),
			DiskGb:           int32(request.DiskGB),
			Internet:         request.Internet,
			IdleTimeoutS:     int32(request.IdleTimeoutS),
			MaxLifetimeS:     int32(request.MaxLifetimeS),
			Pool:             request.Pool,
			PausedRetentionS: int32(request.PausedRetentionS),
		})
	})
	if err != nil {
		return Placement{}, err
	}
	return placementFromProto(provisioned.GetPlacement()), nil
}

// Placement returns where a sandbox runs; ErrSandboxNotFound when it has no
// placement.
func (c *Client) Placement(ctx context.Context, sandboxID string) (Placement, error) {
	found, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*orchestratorv1.GetPlacementResponse, error) {
		return c.sandboxes.GetPlacement(ctx, &orchestratorv1.GetPlacementRequest{SandboxId: sandboxID})
	})
	if err != nil {
		return Placement{}, err
	}
	return placementFromProto(found.GetPlacement()), nil
}

func (c *Client) Pause(ctx context.Context, sandboxID string) error {
	_, err := invoke(ctx, c, lifecycleTimeout, func(ctx context.Context) (*orchestratorv1.PauseSandboxResponse, error) {
		return c.sandboxes.PauseSandbox(ctx, &orchestratorv1.PauseSandboxRequest{SandboxId: sandboxID})
	})
	return err
}

func (c *Client) Resume(ctx context.Context, sandboxID string) error {
	_, err := invoke(ctx, c, lifecycleTimeout, func(ctx context.Context) (*orchestratorv1.ResumeSandboxResponse, error) {
		return c.sandboxes.ResumeSandbox(ctx, &orchestratorv1.ResumeSandboxRequest{SandboxId: sandboxID})
	})
	return err
}

// Destroy removes the sandbox. The exit reason in ctx (exitreason.With) goes
// with it.
func (c *Client) Destroy(ctx context.Context, sandboxID string) error {
	_, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*orchestratorv1.DestroySandboxResponse, error) {
		return c.sandboxes.DestroySandbox(ctx, &orchestratorv1.DestroySandboxRequest{
			SandboxId: sandboxID, ExitReason: exitreason.From(ctx),
		})
	})
	return err
}

func (c *Client) RegisterWorker(ctx context.Context, registration WorkerRegistration) error {
	_, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*orchestratorv1.RegisterWorkerResponse, error) {
		return c.workers.RegisterWorker(ctx, &orchestratorv1.RegisterWorkerRequest{
			WorkerId:            registration.ID,
			Endpoint:            registration.Endpoint,
			Pool:                registration.Pool,
			AllocatableVcpus:    int32(registration.AllocatableVCPUs),
			AllocatableMemoryMb: int32(registration.AllocatableMemoryMB),
			AllocatableDiskGb:   int32(registration.AllocatableDiskGB),
			MaxSandboxes:        int32(registration.MaxSandboxes),
			SupportedImages:     registration.SupportedImages,
			RuntimeClass:        registration.RuntimeClass,
			CheckpointStore:     registration.CheckpointStore,
		})
	})
	return err
}

func (c *Client) Heartbeat(ctx context.Context, workerID string, capacity plane.Capacity) error {
	_, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*orchestratorv1.HeartbeatResponse, error) {
		return c.workers.Heartbeat(ctx, &orchestratorv1.HeartbeatRequest{
			WorkerId: workerID,
			Capacity: &orchestratorv1.Capacity{
				FreeSlots:           int32(capacity.FreeSlots),
				MaxSlots:            int32(capacity.MaxSlots),
				AllocatableVcpus:    int32(capacity.AllocatableVCPUs),
				AllocatableMemoryMb: int32(capacity.AllocatableMemoryMB),
				AllocatableDiskGb:   int32(capacity.AllocatableDiskGB),
				ReservedVcpus:       int32(capacity.ReservedVCPUs),
				ReservedMemoryMb:    int32(capacity.ReservedMemoryMB),
				ReservedDiskGb:      int32(capacity.ReservedDiskGB),
				ReservedSandboxes:   int32(capacity.ReservedSandboxes),
			},
		})
	})
	return err
}

func (c *Client) SetWorkerDraining(ctx context.Context, workerID string, draining bool) error {
	_, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*orchestratorv1.SetWorkerDrainingResponse, error) {
		return c.workers.SetWorkerDraining(ctx, &orchestratorv1.SetWorkerDrainingRequest{WorkerId: workerID, Draining: draining})
	})
	return err
}

// ReportWorkerState reports a sandbox's new state. The exit reason in ctx
// goes with a "destroyed" report.
func (c *Client) ReportWorkerState(ctx context.Context, workerID, sandboxID, state string) error {
	_, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*orchestratorv1.ReportSandboxStateResponse, error) {
		return c.workers.ReportSandboxState(ctx, &orchestratorv1.ReportSandboxStateRequest{
			WorkerId: workerID, SandboxId: sandboxID, State: state, ExitReason: exitreason.From(ctx),
		})
	})
	return err
}

// ReportWorkerLost reports a sandbox whose VM the worker lost, with the reason.
func (c *Client) ReportWorkerLost(ctx context.Context, workerID, sandboxID, reason string) error {
	_, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*orchestratorv1.ReportSandboxLostResponse, error) {
		return c.workers.ReportSandboxLost(ctx, &orchestratorv1.ReportSandboxLostRequest{
			WorkerId: workerID, SandboxId: sandboxID, Reason: reason,
		})
	})
	return err
}

// ReportInventory sends what the worker holds for the orchestrator to
// reconcile its placements with.
func (c *Client) ReportInventory(ctx context.Context, workerID string, inventory WorkerInventory) (ReconcileResult, error) {
	lost := make([]*orchestratorv1.LostSandbox, 0, len(inventory.Lost))
	for _, sandbox := range inventory.Lost {
		lost = append(lost, &orchestratorv1.LostSandbox{SandboxId: sandbox.ID, Reason: sandbox.Reason})
	}
	reconciled, err := invoke(ctx, c, callTimeout, func(ctx context.Context) (*orchestratorv1.ReportInventoryResponse, error) {
		return c.workers.ReportInventory(ctx, &orchestratorv1.ReportInventoryRequest{
			WorkerId:           workerID,
			SandboxIds:         inventory.Sandboxes,
			Lost:               lost,
			DurableCheckpoints: inventory.DurableCheckpoints,
			Complete:           inventory.Complete,
		})
	})
	if err != nil {
		return ReconcileResult{}, err
	}
	return ReconcileResult{
		MarkedLost: reconciled.GetMarkedLostSandboxIds(),
		Released:   reconciled.GetReleasedSandboxIds(),
	}, nil
}

// invoke runs one call (rpc.Invoke) and turns a failure into the errors
// callers act on (clientError).
func invoke[Response any](ctx context.Context, c *Client, timeout time.Duration, call func(context.Context) (Response, error)) (Response, error) {
	if c.err != nil {
		var zero Response
		return zero, c.err
	}
	return rpc.Invoke(ctx, "orchestrator", timeout, call, clientError)
}

// clientError maps a failed call's status back to the errors callers act on,
// by the OrchestratorError detail the orchestrator attaches.
func clientError(err error) error {
	st := status.Convert(err)
	for _, detail := range st.Details() {
		orchestratorErr, ok := detail.(*orchestratorv1.OrchestratorError)
		if !ok {
			continue
		}
		switch orchestratorErr.GetReason() {
		case orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_NO_CAPACITY:
			return fmt.Errorf("%w: %s", ErrNoCapacity, st.Message())
		case orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_SCHEDULER_BUSY:
			return fmt.Errorf("%w: %s", ErrPlacementBusy, st.Message())
		case orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_WORKER_NOT_FOUND:
			return fmt.Errorf("%w: %s", ErrWorkerNotFound, st.Message())
		case orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_SANDBOX_NOT_FOUND:
			return fmt.Errorf("%w: %s", ErrSandboxNotFound, st.Message())
		case orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_INVALID_STATE:
			return fmt.Errorf("%w: %s", ErrInvalidState, st.Message())
		case orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_SANDBOX_LIMIT:
			return fmt.Errorf("%w: %s", ErrSandboxLimit, st.Message())
		case orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_SANDBOX_LOST:
			return &plane.LostError{Reason: orchestratorErr.GetLostReason()}
		}
	}
	if st.Code() == codes.Unavailable {
		return fmt.Errorf("orchestrator %w: %s", plane.ErrUnreachable, st.Message())
	}
	return fmt.Errorf("orchestrator %s: %s", st.Code(), st.Message())
}

func placementFromProto(placement *orchestratorv1.Placement) Placement {
	return Placement{
		SandboxID: placement.GetSandboxId(),
		WorkerID:  placement.GetWorkerId(),
		Endpoint:  placement.GetEndpoint(),
		State:     placement.GetState(),
	}
}

// orchestratorAddress is the host:port of the orchestrator's URL.
func orchestratorAddress(base string) (string, error) {
	address, err := rpc.Address(base)
	if err != nil {
		return "", fmt.Errorf("invalid orchestrator URL: %w", err)
	}
	return address, nil
}
