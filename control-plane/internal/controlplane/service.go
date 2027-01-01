// Package controlplane holds the control-plane side of the split architecture.
//
// Service is a plane.Service implementation with no local VMs. The
// orchestrator resolves durable placement and the control plane sends execution
// directly to the selected worker over its private HTTP endpoint.
package controlplane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/renderops-ai/renderops-sandbox/db/platform"
	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	"github.com/renderops-ai/renderops-sandbox/shared/sandboximage"

	"github.com/google/uuid"
)

type Service struct {
	db           *platform.Client
	orchestrator Orchestrator
	workers      WorkerFactory
}

// Orchestrator is the part of the orchestrator's API the control plane calls
// (orchestrator.Client).
type Orchestrator interface {
	Provision(ctx context.Context, request orchestrator.ProvisionRequest) (orchestrator.Placement, error)
	Placement(ctx context.Context, sandboxID string) (orchestrator.Placement, error)
	Pause(ctx context.Context, sandboxID string) error
	Resume(ctx context.Context, sandboxID string) error
	Destroy(ctx context.Context, sandboxID string) error
}

// Worker is the part of a worker's API the control plane calls directly;
// everything else goes through the orchestrator.
type Worker interface {
	Run(ctx context.Context, sandboxID string, req plane.RunRequest) (plane.ExecResult, error)
	Exec(ctx context.Context, sandboxID string, req plane.ExecRequest) (plane.ExecResult, error)
}

// WorkerFactory returns the client for the worker at a placement's endpoint.
type WorkerFactory func(endpoint string) Worker

var _ plane.Service = (*Service)(nil)

func NewService(db *platform.Client, orchestrationClient Orchestrator, workers WorkerFactory) *Service {
	return &Service{db: db, orchestrator: orchestrationClient, workers: workers}
}

// Create writes the scheduling row first, then asks the orchestrator to reserve
// a healthy worker and boot this exact UUID. The worker never writes Postgres.
func (s *Service) Create(ctx context.Context, userID, billingModel, image string, env map[string]string, vcpus, memoryMB, diskGB int, internet bool, idleTimeout, maxLifetime, pausedRetention time.Duration) (*plane.SessionInfo, error) {
	image, err := sandboximage.Normalize(image)
	if err != nil {
		return nil, err
	}
	// Before the row: a refused create leaves nothing behind.
	if err := requireCredit(ctx, s.db, userID); err != nil {
		return nil, err
	}
	sandboxID := uuid.NewString()
	if err := s.db.InsertSandbox(ctx, platform.Sandbox{
		ID:                sandboxID,
		UserID:            userID,
		Image:             image,
		Name:              "sandbox",
		State:             "scheduling",
		BillingModel:      billingModel,
		VCPUs:             vcpus,
		MemoryMB:          memoryMB,
		DiskGB:            diskGB,
		Internet:          internet,
		IdleTimeoutMs:     int(idleTimeout.Milliseconds()),
		MaxLifetimeMs:     int(maxLifetime.Milliseconds()),
		PausedRetentionMs: int(pausedRetention.Milliseconds()),
	}); err != nil {
		return nil, fmt.Errorf("create sandbox scheduling row: %w", err)
	}

	_, err = s.orchestrator.Provision(ctx, orchestrator.ProvisionRequest{
		CreateRequest: plane.CreateRequest{
			SandboxID:        sandboxID,
			UserID:           userID,
			Image:            image,
			BillingModel:     billingModel,
			Env:              env,
			VCPUs:            vcpus,
			MemoryMB:         memoryMB,
			DiskGB:           diskGB,
			Internet:         internet,
			IdleTimeoutS:     int(idleTimeout.Seconds()),
			MaxLifetimeS:     int(maxLifetime.Seconds()),
			PausedRetentionS: int(pausedRetention.Seconds()),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("provision sandbox: %w", err)
	}

	now := time.Now()
	return &plane.SessionInfo{
		ID:           sandboxID,
		UserID:       userID,
		Image:        image,
		BillingModel: billingModel,
		Env:          env,
		VCPUs:        vcpus,
		MemoryMB:     memoryMB,
		DiskGB:       diskGB,
		Internet:     internet,
		IdleTimeout:  idleTimeout,
		MaxLifetime:  maxLifetime,
		CreatedAt:    now,
		LastUsed:     now,
		State:        plane.StateActive,
	}, nil
}

var (
	// ErrSandboxIDConflict means the requested sandbox ID belongs to another user.
	ErrSandboxIDConflict = errors.New("sandbox id is already used by another user")
	// ErrSandboxGone means the sandbox with the requested ID was destroyed; the
	// ID cannot be reused.
	ErrSandboxGone = errors.New("sandbox was destroyed")
	// ErrSandboxBusy means the sandbox is being provisioned or resumed; retry later.
	ErrSandboxBusy = errors.New("sandbox is busy")
)

// SandboxSpec is a sandbox with a caller-chosen ID (see CreateWithID).
type SandboxSpec struct {
	ID           string // a UUID
	UserID       string
	Name         string
	BillingModel string
	Image        string
	Env          map[string]string
	VCPUs        int
	MemoryMB     int
	DiskGB       int
	Internet     bool
	IdleTimeout  time.Duration
	MaxLifetime  time.Duration
}

// sandboxRows is the part of the platform database CreateWithID needs.
type sandboxRows interface {
	GetSandbox(ctx context.Context, id string) (platform.SandboxRef, bool, error)
	InsertSandbox(ctx context.Context, sb platform.Sandbox) error
}

// provisioner is the part of the orchestrator client CreateWithID needs.
type provisioner interface {
	Provision(ctx context.Context, request orchestrator.ProvisionRequest) (orchestrator.Placement, error)
}

// CreateWithID creates a sandbox whose ID the caller chose (the agent-session
// runner reserves it before provisioning, so a retry never leaks a second VM).
// It is idempotent: when a row with that ID already exists for the same owner,
// the existing sandbox is returned (active or paused) or its interrupted
// provisioning is retried (scheduling or error). A row of another owner, a
// destroyed row, or one that is provisioning/resuming right now is an error.
func (s *Service) CreateWithID(ctx context.Context, spec SandboxSpec) (*plane.SessionInfo, error) {
	return createWithID(ctx, s.db, creditProvisioner{provisioner: s.orchestrator, db: s.db}, spec)
}

func createWithID(ctx context.Context, rows sandboxRows, orch provisioner, spec SandboxSpec) (*plane.SessionInfo, error) {
	id, err := uuid.Parse(spec.ID)
	if err != nil {
		return nil, fmt.Errorf("sandbox id %q must be a UUID: %w", spec.ID, err)
	}
	// Rows are looked up by id::text, which Postgres renders in lower case.
	spec.ID = id.String()
	if strings.TrimSpace(spec.UserID) == "" {
		return nil, errors.New("sandbox owner is required")
	}
	if spec.Image, err = sandboximage.Normalize(spec.Image); err != nil {
		return nil, err
	}
	if spec.Name == "" {
		spec.Name = "sandbox"
	}

	ref, found, err := rows.GetSandbox(ctx, spec.ID)
	if err != nil {
		return nil, fmt.Errorf("look up sandbox %s: %w", spec.ID, err)
	}
	if !found {
		insertErr := rows.InsertSandbox(ctx, platform.Sandbox{
			ID:            spec.ID,
			UserID:        spec.UserID,
			Image:         spec.Image,
			Name:          spec.Name,
			State:         "scheduling",
			BillingModel:  spec.BillingModel,
			VCPUs:         spec.VCPUs,
			MemoryMB:      spec.MemoryMB,
			DiskGB:        spec.DiskGB,
			Internet:      spec.Internet,
			IdleTimeoutMs: int(spec.IdleTimeout.Milliseconds()),
			MaxLifetimeMs: int(spec.MaxLifetime.Milliseconds()),
		})
		if insertErr == nil {
			return provisionWithID(ctx, orch, spec)
		}
		// A concurrent create of the same ID may have won the insert.
		ref, found, err = rows.GetSandbox(ctx, spec.ID)
		if err != nil || !found {
			return nil, fmt.Errorf("create sandbox scheduling row: %w", insertErr)
		}
	}

	if ref.UserID != spec.UserID {
		return nil, fmt.Errorf("%w: %s", ErrSandboxIDConflict, spec.ID)
	}
	switch ref.State {
	case "active", "paused":
		return sessionInfoFromRef(ref, spec), nil
	case "scheduling", "error":
		// The earlier create stopped before the sandbox was placed (or its
		// placement failed and was released); placing it again is safe.
		slog.Info("retrying provisioning of existing sandbox", "sandbox_id", spec.ID, "state", ref.State)
		return provisionWithID(ctx, orch, spec)
	case "provisioning", "resuming":
		return nil, fmt.Errorf("%w: sandbox %s is %s", ErrSandboxBusy, spec.ID, ref.State)
	default:
		return nil, fmt.Errorf("%w: sandbox %s is %s", ErrSandboxGone, spec.ID, ref.State)
	}
}

func provisionWithID(ctx context.Context, orch provisioner, spec SandboxSpec) (*plane.SessionInfo, error) {
	if _, err := orch.Provision(ctx, orchestrator.ProvisionRequest{
		CreateRequest: plane.CreateRequest{
			SandboxID:    spec.ID,
			UserID:       spec.UserID,
			Image:        spec.Image,
			BillingModel: spec.BillingModel,
			Env:          spec.Env,
			VCPUs:        spec.VCPUs,
			MemoryMB:     spec.MemoryMB,
			DiskGB:       spec.DiskGB,
			Internet:     spec.Internet,
			IdleTimeoutS: int(spec.IdleTimeout.Seconds()),
			MaxLifetimeS: int(spec.MaxLifetime.Seconds()),
		},
	}); err != nil {
		return nil, fmt.Errorf("provision sandbox %s: %w", spec.ID, err)
	}
	now := time.Now()
	return &plane.SessionInfo{
		ID:           spec.ID,
		UserID:       spec.UserID,
		Image:        spec.Image,
		BillingModel: spec.BillingModel,
		Env:          spec.Env,
		VCPUs:        spec.VCPUs,
		MemoryMB:     spec.MemoryMB,
		DiskGB:       spec.DiskGB,
		Internet:     spec.Internet,
		IdleTimeout:  spec.IdleTimeout,
		MaxLifetime:  spec.MaxLifetime,
		CreatedAt:    now,
		LastUsed:     now,
		State:        plane.StateActive,
	}, nil
}

func sessionInfoFromRef(ref platform.SandboxRef, spec SandboxSpec) *plane.SessionInfo {
	state := plane.StateActive
	if ref.State == "paused" {
		state = plane.StatePaused
	}
	return &plane.SessionInfo{
		ID:           ref.ID,
		UserID:       ref.UserID,
		Image:        ref.Image,
		BillingModel: ref.BillingModel,
		VCPUs:        ref.VCPUs,
		MemoryMB:     ref.MemoryMB,
		DiskGB:       ref.DiskGB,
		Internet:     ref.Internet,
		IdleTimeout:  time.Duration(ref.IdleTimeoutMs) * time.Millisecond,
		MaxLifetime:  spec.MaxLifetime,
		CreatedAt:    ref.Created,
		LastUsed:     ref.LastUsed,
		State:        state,
	}
}

func (s *Service) Execute(ctx context.Context, sessionID, code, language string, timeoutSec int) (plane.ExecResult, error) {
	worker, err := s.worker(ctx, sessionID)
	if err != nil {
		return plane.ExecResult{}, err
	}
	res, err := worker.Run(ctx, sessionID, plane.RunRequest{Code: code, Language: language, TimeoutS: timeoutSec})
	return res, s.reconcile(ctx, sessionID, err)
}

func (s *Service) Exec(ctx context.Context, sessionID, command string, timeoutSec int) (plane.ExecResult, error) {
	return s.exec(ctx, sessionID, plane.ExecRequest{Command: command, TimeoutS: timeoutSec})
}

// ExecQuiet is Exec for platform-internal commands (agent sessions, the
// platform's own reads through the public exec API): the guest keeps the
// command's output out of the sandbox's log stream. The output is still
// returned.
func (s *Service) ExecQuiet(ctx context.Context, sessionID, command string, timeoutSec int) (plane.ExecResult, error) {
	return s.exec(ctx, sessionID, plane.ExecRequest{Command: command, TimeoutS: timeoutSec, Quiet: true})
}

func (s *Service) exec(ctx context.Context, sessionID string, req plane.ExecRequest) (plane.ExecResult, error) {
	worker, err := s.worker(ctx, sessionID)
	if err != nil {
		return plane.ExecResult{}, err
	}
	res, err := worker.Exec(ctx, sessionID, req)
	return res, s.reconcile(ctx, sessionID, err)
}

// ExecIfActive runs a shell command only while the sandbox is running. Unlike
// Exec it never resumes a paused sandbox: it fails with plane.ErrSandboxNotActive,
// and the worker does too if the sandbox pauses before the command reaches it.
// A passive command (the dashboard reading files) does not count as activity,
// so the sandbox's idle timer is left alone. A quiet command's output stays
// out of the sandbox's log stream.
func (s *Service) ExecIfActive(ctx context.Context, sandboxID, command string, timeoutSec int, opts plane.ExecOptions) (plane.ExecResult, error) {
	worker := func(endpoint string) workerExecer { return s.workers(endpoint) }
	res, err := execIfActive(ctx, s.orchestrator, worker, sandboxID, plane.ExecRequest{
		Command: command, TimeoutS: timeoutSec, ActiveOnly: true, Passive: opts.Passive, Quiet: opts.Quiet,
	})
	if err != nil {
		return res, err
	}
	if !opts.Passive {
		s.db.TouchSandbox(ctx, sandboxID)
	}
	return res, nil
}

// placementGetter is the part of the orchestrator client execIfActive needs.
type placementGetter interface {
	Placement(ctx context.Context, sandboxID string) (orchestrator.Placement, error)
}

// workerExecer is the part of the worker client execIfActive needs.
type workerExecer interface {
	Exec(ctx context.Context, sandboxID string, req plane.ExecRequest) (plane.ExecResult, error)
}

func execIfActive(ctx context.Context, orch placementGetter, worker func(endpoint string) workerExecer, sandboxID string, req plane.ExecRequest) (plane.ExecResult, error) {
	placement, err := orch.Placement(ctx, sandboxID)
	if err != nil {
		return plane.ExecResult{}, fmt.Errorf("resolve sandbox worker: %w", err)
	}
	if placement.State != "active" {
		return plane.ExecResult{}, fmt.Errorf("%w: sandbox %s is %s", plane.ErrSandboxNotActive, sandboxID, placement.State)
	}
	if placement.Endpoint == "" {
		return plane.ExecResult{}, fmt.Errorf("sandbox %s has no worker endpoint", sandboxID)
	}
	res, err := worker(placement.Endpoint).Exec(ctx, sandboxID, req)
	if err != nil {
		return plane.ExecResult{}, fmt.Errorf("exec on worker %s: %w", placement.WorkerID, err)
	}
	return res, nil
}

// reconcile self-heals zombie rows: if the agent no longer has the VM (e.g. it
// restarted and lost all in-memory VMs), the DB row is still "active" but dead.
// On a not-found error we mark it destroyed so it drops out of the dashboard,
// and return a clear message instead of the raw agent error.
func (s *Service) reconcile(ctx context.Context, sessionID string, err error) error {
	if err == nil {
		s.db.TouchSandbox(ctx, sessionID)
		return nil
	}
	// A lost VM is reported by the worker; the row becomes "lost", not destroyed.
	if !errors.Is(err, plane.ErrSandboxNotFound) {
		return err
	}
	_ = s.orchestrator.Destroy(ctx, sessionID)
	return fmt.Errorf("%w: its VM was reclaimed", plane.ErrSandboxNotFound)
}

func (s *Service) Pause(ctx context.Context, sessionID string) error {
	return s.orchestrator.Pause(ctx, sessionID)
}

func (s *Service) Resume(ctx context.Context, sessionID string) error {
	return creditResumer{placementResumer: s.orchestrator, db: s.db}.Resume(ctx, sessionID)
}

func (s *Service) Destroy(ctx context.Context, sessionID string) error {
	return s.orchestrator.Destroy(ctx, sessionID)
}

// worker returns a client for the worker running the sandbox, resuming the
// sandbox first if it is paused (see activePlacement).
func (s *Service) worker(ctx context.Context, sandboxID string) (Worker, error) {
	placement, err := activePlacement(ctx, creditResumer{placementResumer: s.orchestrator, db: s.db}, sandboxID)
	if err != nil {
		return nil, err
	}
	return s.workers(placement.Endpoint), nil
}

// placementResumer is the part of the orchestrator client activePlacement needs.
type placementResumer interface {
	Placement(ctx context.Context, sandboxID string) (orchestrator.Placement, error)
	Resume(ctx context.Context, sandboxID string) error
}

// activePlacement resolves the sandbox's worker. A paused sandbox is resumed
// first through the orchestrator, the same path as POST /session/{id}/resume:
// the row moves paused -> resuming -> active with capacity reserved, and a
// failed resume returns it to paused. Sending the command straight to the
// worker instead would let the worker restore the VM on its own, which the
// orchestrator rejects (paused -> active), leaving the VM running while the
// sandbox still reads as paused.
func activePlacement(ctx context.Context, orch placementResumer, sandboxID string) (orchestrator.Placement, error) {
	placement, err := orch.Placement(ctx, sandboxID)
	if err != nil {
		return orchestrator.Placement{}, fmt.Errorf("resolve sandbox worker: %w", err)
	}
	if placement.State != "paused" {
		return placement, nil
	}
	slog.Info("resuming paused sandbox before execution", "sandbox_id", sandboxID, "worker_id", placement.WorkerID)
	if err := orch.Resume(ctx, sandboxID); err != nil {
		return orchestrator.Placement{}, fmt.Errorf("resume paused sandbox %s: %w", sandboxID, err)
	}
	// Read it again: a sandbox whose worker was unavailable resumes on another.
	resumed, err := orch.Placement(ctx, sandboxID)
	if err != nil {
		return orchestrator.Placement{}, fmt.Errorf("resolve resumed sandbox worker: %w", err)
	}
	return resumed, nil
}

// lostReasonReader is the part of the platform database LostSandbox needs.
type lostReasonReader interface {
	GetSandbox(ctx context.Context, id string) (platform.SandboxRef, bool, error)
	SandboxLostReason(ctx context.Context, sandboxID string) (string, error)
}

// LostSandbox reports whether the sandbox is lost (its VM is gone and nothing
// can resume it), with its owner and the reason recorded when it was lost.
func (s *Service) LostSandbox(ctx context.Context, id string) (userID, reason string, lost bool) {
	return lostSandbox(ctx, s.db, id)
}

func lostSandbox(ctx context.Context, rows lostReasonReader, id string) (string, string, bool) {
	ref, ok, err := rows.GetSandbox(ctx, id)
	if err != nil {
		slog.Warn("read sandbox for lost check failed", "sandbox_id", id, "err", err)
		return "", "", false
	}
	if !ok || ref.State != "lost" {
		return "", "", false
	}
	reason, err := rows.SandboxLostReason(ctx, ref.ID)
	if err != nil {
		slog.Warn("read sandbox lost reason failed", "sandbox_id", id, "err", err)
	}
	if reason == "" {
		reason = "VM is gone"
	}
	return ref.UserID, reason, true
}

// DestroyingSandbox reports whether id is a sandbox whose destroy failed
// partway, and its owner. Deleting it again finishes the destroy.
func (s *Service) DestroyingSandbox(ctx context.Context, id string) (userID string, destroying bool) {
	ref, ok, err := s.db.GetSandbox(ctx, id)
	if err != nil {
		slog.Warn("read sandbox for destroying check failed", "sandbox_id", id, "err", err)
		return "", false
	}
	if !ok || ref.State != "destroying" {
		return "", false
	}
	return ref.UserID, true
}

// GetSession reads the sandbox row; destroyed sandboxes read as gone.
func (s *Service) GetSession(ctx context.Context, id string) (*plane.SessionInfo, bool) {
	ref, ok, err := s.db.GetSandbox(ctx, id)
	if err != nil || !ok {
		return nil, false
	}
	return sessionFromRow(ref)
}

// sessionFromRow is the plane view of a sandbox row; ok=false for rows that
// are neither active nor paused.
func sessionFromRow(ref platform.SandboxRef) (*plane.SessionInfo, bool) {
	var state plane.SessionState
	switch ref.State {
	case "active":
		state = plane.StateActive
	case "paused":
		state = plane.StatePaused
	default:
		// Scheduling/provisioning/error/destroying rows remain visible in the
		// dashboard, but cannot accept execution or lifecycle commands.
		return nil, false
	}
	info := &plane.SessionInfo{
		ID:           ref.ID,
		UserID:       ref.UserID,
		Image:        ref.Image,
		BillingModel: ref.BillingModel,
		VCPUs:        ref.VCPUs,
		MemoryMB:     ref.MemoryMB,
		DiskGB:       ref.DiskGB,
		Internet:     ref.Internet,
		IdleTimeout:  time.Duration(ref.IdleTimeoutMs) * time.Millisecond,
		CreatedAt:    ref.Created,
		LastUsed:     ref.LastUsed,
		State:        state,
	}
	if ref.PausedAt != nil {
		info.PausedAt = *ref.PausedAt
	}
	if ref.PausedRetentionMs != nil {
		info.PausedRetention = time.Duration(*ref.PausedRetentionMs) * time.Millisecond
	}
	return info, true
}
