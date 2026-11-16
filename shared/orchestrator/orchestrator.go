// Package orchestrator is how other services reach the orchestrator: its
// gRPC client and the types and errors its callers share. The orchestrator
// itself (placement, lifecycle, its gRPC server) lives in the orchestrator
// module.
package orchestrator

import (
	"errors"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

var (
	ErrNoCapacity      = errors.New("no healthy worker has sufficient capacity")
	ErrPlacementBusy   = errors.New("worker placement is temporarily contended")
	ErrWorkerNotFound  = errors.New("worker not found")
	ErrSandboxNotFound = errors.New("sandbox not found")
	ErrInvalidState    = errors.New("sandbox lifecycle transition is no longer valid")
	// ErrSandboxLimit means the owner already has as many running sandboxes as
	// the execution policy allows (max_sessions); paused ones don't count.
	ErrSandboxLimit = errors.New("running sandbox limit reached")
)

// TokenMetadata is the gRPC metadata key that carries a caller's token: the
// control token or the worker token, whichever API the caller uses.
const TokenMetadata = "x-orchestrator-token"

type WorkerRegistration struct {
	ID                  string
	Endpoint            string
	Pool                string
	AllocatableVCPUs    int
	AllocatableMemoryMB int
	AllocatableDiskGB   int
	MaxSandboxes        int
	SupportedImages     []string
	// RuntimeClass and CheckpointStore decide which workers a paused sandbox
	// can move between: both must match. An empty RuntimeClass takes none.
	RuntimeClass    string
	CheckpointStore string
}

type PlacementRequest struct {
	Pool              string
	Image             string
	ExcludedWorkerIDs []string
}

// PlacementPolicy is owned by the orchestrator and cannot be overridden by an
// API caller. Workers continue to advertise their physical capacity.
type PlacementPolicy struct {
	CPUOvercommitRatio    float64
	MemoryOvercommitRatio float64
}

type Placement struct {
	SandboxID string
	WorkerID  string
	Endpoint  string
	State     string
}

type ProvisionRequest struct {
	Pool string
	plane.CreateRequest
}

// WorkerInventory is what a worker holds, sent on start and periodically.
type WorkerInventory struct {
	// Sandboxes are the ids of every sandbox the worker runs or keeps paused.
	Sandboxes []string
	// Lost are sandboxes the worker lost whose report it has not had
	// acknowledged.
	Lost []LostSandbox
	// DurableCheckpoints is true when the worker checkpoints paused sandboxes
	// to object storage, so a paused sandbox can outlive its local files.
	DurableCheckpoints bool
	// Complete is false when the worker could not recover its paused
	// sandboxes at start, so missing paused rows prove nothing.
	Complete bool
}

// LostSandbox is a sandbox a worker lost, with the reason.
type LostSandbox struct {
	ID     string
	Reason string
}

// PlacedSandbox is a sandbox row placed on a worker.
type PlacedSandbox struct {
	ID        string
	State     string
	UpdatedAt time.Time
}

// ReconcileResult is what a reconcile changed.
type ReconcileResult struct {
	MarkedLost []string
	// Released are sandboxes the worker holds that moved to another worker:
	// it drops its local copy and must not delete their checkpoints.
	Released []string
}
