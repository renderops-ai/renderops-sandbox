// Package service owns durable worker registration and sandbox placement.
// It does not proxy execution traffic; the control plane uses the selected
// worker endpoint directly after placement.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	"github.com/renderops-ai/renderops-sandbox/shared/sandboximage"
)

var workerIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

const (
	maxPlacementAttempts  = 9
	initialContentionWait = 5 * time.Millisecond
	maxContentionWait     = 100 * time.Millisecond
	// destroyTimeout bounds a destroy: the worker call (up to a minute) and
	// the state updates around it.
	destroyTimeout = 2 * time.Minute
	// stuckDestroyBatch bounds one RetryStuckDestroys pass.
	stuckDestroyBatch = 100
)

type WorkerClient interface {
	Create(context.Context, plane.CreateRequest) (plane.CreateResponse, error)
	Pause(context.Context, string) error
	Resume(context.Context, string) error
	// Adopt resumes a sandbox the worker may not hold, from its durable
	// checkpoint: one moving here, or one whose local copy the worker dropped.
	Adopt(context.Context, string, plane.Adoption) error
	Destroy(context.Context, string) error
}

type WorkerClientFactory func(endpoint string) WorkerClient

type Store interface {
	RegisterWorker(context.Context, orchestrator.WorkerRegistration, time.Time) error
	RecordHeartbeat(context.Context, string, plane.Capacity, time.Time) error
	SetWorkerDraining(context.Context, string, bool) error
	ReservePlacement(context.Context, string, orchestrator.PlacementRequest, orchestrator.PlacementPolicy, time.Time) (orchestrator.Placement, error)
	GetPlacement(context.Context, string) (orchestrator.Placement, bool, error)
	UpdatePlacementState(context.Context, string, string, []string, string) error
	PausePlacement(context.Context, string, string) error
	ReserveResume(context.Context, string, string, orchestrator.PlacementPolicy, time.Time) error
	CancelResume(context.Context, string, string) error
	// ReserveMove re-points a paused sandbox from an unavailable worker to a
	// compatible one and marks it resuming; ErrNoCapacity when none fits.
	ReserveMove(ctx context.Context, sandboxID, fromWorkerID string, policy orchestrator.PlacementPolicy, healthyAfter time.Time) (orchestrator.Placement, error)
	// CancelMove returns a failed move to the old worker, paused.
	CancelMove(ctx context.Context, sandboxID, toWorkerID, fromWorkerID string) error
	// Adoption is what a worker needs, besides the checkpoint, to take over a sandbox.
	Adoption(ctx context.Context, sandboxID string) (plane.Adoption, error)
	// ListMovedAway returns the ids placed on a worker other than workerID.
	ListMovedAway(ctx context.Context, workerID string, ids []string) ([]string, error)
	ReleasePlacement(context.Context, string, string) error
	ReleaseWorkerPlacement(context.Context, string, string, string) error
	// ListWorkerPlacements returns the rows placed on a worker in the given states.
	ListWorkerPlacements(ctx context.Context, workerID string, states []string) ([]orchestrator.PlacedSandbox, error)
	// MarkPlacementLost moves a row placed on workerID in one of fromStates
	// (and, when unchangedSince is set, not updated after it) to "lost",
	// releases its placement and records the reason. It reports whether it
	// changed the row.
	MarkPlacementLost(ctx context.Context, sandboxID, workerID string, fromStates []string, unchangedSince time.Time, reason string) (bool, error)
	// ListStuckDestroys returns up to limit sandboxes "destroying" for longer
	// than olderThan (by the database's clock) on a worker that heartbeat
	// after healthyAfter, oldest first.
	ListStuckDestroys(ctx context.Context, olderThan time.Duration, healthyAfter time.Time, limit int) ([]string, error)
}

type Service struct {
	store           Store
	heartbeatTTL    time.Duration
	now             func() time.Time
	workerClient    WorkerClientFactory
	placementPolicy orchestrator.PlacementPolicy
	waitForRetry    func(context.Context, time.Duration) error
}

type Option func(*Service)

func WithWorkerClientFactory(factory WorkerClientFactory) Option {
	return func(service *Service) {
		service.workerClient = factory
	}
}

func WithPlacementPolicy(policy orchestrator.PlacementPolicy) Option {
	return func(service *Service) {
		service.placementPolicy = normalizePlacementPolicy(policy)
	}
}

func NewService(store Store, heartbeatTTL time.Duration, options ...Option) *Service {
	if heartbeatTTL <= 0 {
		heartbeatTTL = 30 * time.Second
	}
	service := &Service{
		store:           store,
		heartbeatTTL:    heartbeatTTL,
		now:             time.Now,
		placementPolicy: normalizePlacementPolicy(orchestrator.PlacementPolicy{}),
		waitForRetry:    waitWithJitter,
	}
	for _, option := range options {
		option(service)
	}
	return service
}

func (s *Service) RegisterWorker(ctx context.Context, registration orchestrator.WorkerRegistration) error {
	registration.ID = strings.TrimSpace(registration.ID)
	registration.RuntimeClass = strings.TrimSpace(registration.RuntimeClass)
	registration.CheckpointStore = strings.TrimSpace(registration.CheckpointStore)
	registration.Endpoint = strings.TrimRight(strings.TrimSpace(registration.Endpoint), "/")
	registration.Pool = strings.TrimSpace(registration.Pool)
	if registration.Pool == "" {
		registration.Pool = "default"
	}
	if len(registration.SupportedImages) == 0 {
		registration.SupportedImages = []string{sandboximage.Default}
	}
	seenImages := make(map[string]struct{}, len(registration.SupportedImages))
	normalizedImages := make([]string, 0, len(registration.SupportedImages))
	for _, value := range registration.SupportedImages {
		image, err := sandboximage.Normalize(value)
		if err != nil {
			return err
		}
		if _, exists := seenImages[image]; !exists {
			seenImages[image] = struct{}{}
			normalizedImages = append(normalizedImages, image)
		}
	}
	registration.SupportedImages = normalizedImages
	if !workerIDPattern.MatchString(registration.ID) {
		return fmt.Errorf("invalid worker id %q", registration.ID)
	}
	if err := validateEndpoint(registration.Endpoint); err != nil {
		return err
	}
	if registration.AllocatableVCPUs <= 0 ||
		registration.AllocatableMemoryMB <= 0 ||
		registration.AllocatableDiskGB <= 0 ||
		registration.MaxSandboxes <= 0 {
		return errors.New("worker allocatable resources and max_sandboxes must be positive")
	}
	err := s.store.RegisterWorker(ctx, registration, s.now().UTC())
	if err != nil {
		logOrchestrator(ctx, slog.LevelWarn, "worker registration failed",
			"worker_id", registration.ID, "err", err)
		return err
	}
	logOrchestrator(ctx, slog.LevelInfo, "worker registered",
		"worker_id", registration.ID,
		"pool", registration.Pool,
		"allocatable_vcpus", registration.AllocatableVCPUs,
		"allocatable_memory_mb", registration.AllocatableMemoryMB,
		"allocatable_disk_gb", registration.AllocatableDiskGB,
		"max_sandboxes", registration.MaxSandboxes,
		"runtime_class", registration.RuntimeClass,
		"checkpoint_store", registration.CheckpointStore)
	return nil
}

func (s *Service) Heartbeat(ctx context.Context, workerID string, capacity plane.Capacity) error {
	workerID = strings.TrimSpace(workerID)
	if !workerIDPattern.MatchString(workerID) {
		return fmt.Errorf("invalid worker id %q", workerID)
	}
	err := s.store.RecordHeartbeat(ctx, workerID, capacity, s.now().UTC())
	if err != nil {
		logOrchestrator(ctx, slog.LevelWarn, "worker heartbeat failed",
			"worker_id", workerID, "err", err)
	}
	return err
}

func (s *Service) SetWorkerDraining(ctx context.Context, workerID string, draining bool) error {
	workerID = strings.TrimSpace(workerID)
	if !workerIDPattern.MatchString(workerID) {
		return fmt.Errorf("invalid worker id %q", workerID)
	}
	err := s.store.SetWorkerDraining(ctx, workerID, draining)
	if err != nil {
		logOrchestrator(ctx, slog.LevelWarn, "worker draining update failed",
			"worker_id", workerID, "draining", draining, "err", err)
		return err
	}
	logOrchestrator(ctx, slog.LevelInfo, "worker draining updated",
		"worker_id", workerID, "draining", draining)
	return nil
}

func (s *Service) Place(ctx context.Context, sandboxID string, request orchestrator.PlacementRequest) (orchestrator.Placement, error) {
	startedAt := time.Now()
	sandboxID = strings.TrimSpace(sandboxID)
	request.Pool = strings.TrimSpace(request.Pool)
	if sandboxID == "" {
		return orchestrator.Placement{}, errors.New("sandbox id is required")
	}
	if request.Pool == "" {
		request.Pool = "default"
	}
	image, err := sandboximage.Normalize(request.Image)
	if err != nil {
		return orchestrator.Placement{}, err
	}
	request.Image = image
	healthyAfter := s.now().UTC().Add(-s.heartbeatTTL)
	for attempt := 0; attempt < maxPlacementAttempts; attempt++ {
		placement, err := s.store.ReservePlacement(ctx, sandboxID, request, s.placementPolicy, healthyAfter)
		if !errors.Is(err, orchestrator.ErrPlacementBusy) {
			if err != nil {
				logOrchestrator(ctx, slog.LevelWarn, "placement failed",
					"sandbox_id", sandboxID,
					"pool", request.Pool,
					"image", request.Image,
					"attempts", attempt+1,
					"duration_ms", time.Since(startedAt).Milliseconds(),
					"err", err)
			} else {
				logOrchestrator(ctx, slog.LevelInfo, "placement reserved",
					"sandbox_id", sandboxID,
					"worker_id", placement.WorkerID,
					"state", placement.State,
					"attempts", attempt+1,
					"duration_ms", time.Since(startedAt).Milliseconds())
			}
			return placement, err
		}
		if attempt == maxPlacementAttempts-1 {
			logOrchestrator(ctx, slog.LevelWarn, "placement contended",
				"sandbox_id", sandboxID,
				"attempts", maxPlacementAttempts,
				"duration_ms", time.Since(startedAt).Milliseconds())
			return orchestrator.Placement{}, orchestrator.ErrPlacementBusy
		}
		if err := s.waitForRetry(ctx, contentionWait(attempt)); err != nil {
			return orchestrator.Placement{}, err
		}
	}
	return orchestrator.Placement{}, orchestrator.ErrPlacementBusy
}

func contentionWait(attempt int) time.Duration {
	wait := initialContentionWait << attempt
	if wait > maxContentionWait {
		return maxContentionWait
	}
	return wait
}

func waitWithJitter(ctx context.Context, ceiling time.Duration) error {
	wait := time.Duration(rand.Int63n(int64(ceiling) + 1))
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func normalizePlacementPolicy(policy orchestrator.PlacementPolicy) orchestrator.PlacementPolicy {
	if policy.CPUOvercommitRatio < 1 {
		policy.CPUOvercommitRatio = 1
	}
	if policy.MemoryOvercommitRatio < 1 {
		policy.MemoryOvercommitRatio = 1
	}
	return policy
}

func (s *Service) Placement(ctx context.Context, sandboxID string) (orchestrator.Placement, bool, error) {
	if strings.TrimSpace(sandboxID) == "" {
		return orchestrator.Placement{}, false, errors.New("sandbox id is required")
	}
	return s.store.GetPlacement(ctx, sandboxID)
}

// Provision reserves capacity before booting and finalizes the sandbox only
// after the worker confirms that its guest agent is ready.
func (s *Service) Provision(ctx context.Context, request orchestrator.ProvisionRequest) (result orchestrator.Placement, resultErr error) {
	startedAt := time.Now()
	selectedWorkerID := ""
	defer func() {
		attributes := []any{
			"sandbox_id", strings.TrimSpace(request.SandboxID),
			"worker_id", selectedWorkerID,
			"duration_ms", time.Since(startedAt).Milliseconds(),
		}
		if resultErr != nil {
			attributes = append(attributes, "err", resultErr)
			logOrchestrator(ctx, slog.LevelError, "sandbox provision failed", attributes...)
			return
		}
		logOrchestrator(ctx, slog.LevelInfo, "sandbox provision completed", attributes...)
	}()
	logOrchestrator(ctx, slog.LevelInfo, "sandbox provision started",
		"sandbox_id", strings.TrimSpace(request.SandboxID),
		"pool", strings.TrimSpace(request.Pool),
		"image", request.Image)
	if s.workerClient == nil {
		return orchestrator.Placement{}, errors.New("worker client is not configured")
	}
	sandboxID := strings.TrimSpace(request.SandboxID)
	if sandboxID == "" {
		return orchestrator.Placement{}, errors.New("sandbox id is required")
	}
	image, err := sandboximage.Normalize(request.Image)
	if err != nil {
		return orchestrator.Placement{}, err
	}
	request.Image = image

	var placement orchestrator.Placement
	var response plane.CreateResponse
	excludedWorkerIDs := make([]string, 0, 3)
	for {
		var err error
		placement, err = s.Place(ctx, sandboxID, orchestrator.PlacementRequest{
			Pool: request.Pool, Image: image, ExcludedWorkerIDs: excludedWorkerIDs,
		})
		if err != nil {
			if !errors.Is(err, orchestrator.ErrSandboxNotFound) {
				if releaseErr := s.store.ReleasePlacement(ctx, sandboxID, "error"); releaseErr != nil {
					return orchestrator.Placement{}, errors.Join(err, fmt.Errorf("mark unscheduled sandbox failed: %w", releaseErr))
				}
			}
			return orchestrator.Placement{}, err
		}
		selectedWorkerID = placement.WorkerID
		if placement.State == "active" {
			return placement, nil
		}

		workerStartedAt := time.Now()
		response, err = s.workerClient(placement.Endpoint).Create(ctx, request.CreateRequest)
		if !errors.Is(err, plane.ErrNoCapacity) {
			if err == nil {
				logOrchestrator(ctx, slog.LevelInfo, "worker sandbox create completed",
					"sandbox_id", sandboxID,
					"worker_id", placement.WorkerID,
					"duration_ms", time.Since(workerStartedAt).Milliseconds())
				break
			}
			// A timeout may happen after the worker completed the boot. Destroy by
			// idempotency key before releasing the durable placement.
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			_ = s.workerClient(placement.Endpoint).Destroy(cleanupCtx, sandboxID)
			cancel()
			releaseErr := s.store.ReleasePlacement(ctx, sandboxID, "error")
			if releaseErr != nil {
				return orchestrator.Placement{}, errors.Join(
					fmt.Errorf("provision sandbox on worker: %w", err),
					fmt.Errorf("release failed placement: %w", releaseErr),
				)
			}
			return orchestrator.Placement{}, fmt.Errorf("provision sandbox on worker: %w", err)
		}

		logOrchestrator(ctx, slog.LevelWarn, "worker rejected sandbox capacity",
			"sandbox_id", sandboxID,
			"worker_id", placement.WorkerID,
			"duration_ms", time.Since(workerStartedAt).Milliseconds())
		excludedWorkerIDs = append(excludedWorkerIDs, placement.WorkerID)
		if releaseErr := s.store.ReleasePlacement(ctx, sandboxID, "scheduling"); releaseErr != nil {
			return orchestrator.Placement{}, errors.Join(err, fmt.Errorf("release rejected placement: %w", releaseErr))
		}
	}

	if response.SandboxID != sandboxID {
		releaseErr := s.store.ReleasePlacement(ctx, sandboxID, "error")
		mismatch := fmt.Errorf("worker returned sandbox id %q, expected %q", response.SandboxID, sandboxID)
		if releaseErr != nil {
			return orchestrator.Placement{}, errors.Join(mismatch, fmt.Errorf("release mismatched placement: %w", releaseErr))
		}
		return orchestrator.Placement{}, mismatch
	}
	if err := s.store.UpdatePlacementState(ctx, sandboxID, placement.WorkerID, []string{"provisioning"}, "active"); err != nil {
		return orchestrator.Placement{}, fmt.Errorf("mark sandbox active: %w", err)
	}
	return placement, nil
}

func (s *Service) Pause(ctx context.Context, sandboxID string) (resultErr error) {
	startedAt := time.Now()
	workerID := ""
	logOrchestrator(ctx, slog.LevelInfo, "sandbox lifecycle started",
		"operation", "pause", "sandbox_id", strings.TrimSpace(sandboxID))
	defer func() {
		logLifecycleResult(ctx, "pause", sandboxID, workerID, startedAt, resultErr)
	}()
	if s.workerClient == nil {
		return errors.New("worker client is not configured")
	}
	placement, ok, err := s.Placement(ctx, sandboxID)
	if err != nil {
		return err
	}
	if !ok {
		return orchestrator.ErrSandboxNotFound
	}
	workerID = placement.WorkerID
	if err := s.workerClient(placement.Endpoint).Pause(ctx, sandboxID); err != nil {
		var lost *plane.LostError
		if errors.As(err, &lost) {
			s.markLostAfterWorker(ctx, sandboxID, placement.WorkerID, lost)
		}
		return err
	}
	return s.store.PausePlacement(ctx, sandboxID, placement.WorkerID)
}

func (s *Service) Resume(ctx context.Context, sandboxID string) (resultErr error) {
	startedAt := time.Now()
	workerID := ""
	logOrchestrator(ctx, slog.LevelInfo, "sandbox lifecycle started",
		"operation", "resume", "sandbox_id", strings.TrimSpace(sandboxID))
	defer func() {
		logLifecycleResult(ctx, "resume", sandboxID, workerID, startedAt, resultErr)
	}()
	if s.workerClient == nil {
		return errors.New("worker client is not configured")
	}
	placement, ok, err := s.Placement(ctx, sandboxID)
	if err != nil {
		return err
	}
	if !ok {
		return orchestrator.ErrSandboxNotFound
	}
	workerID = placement.WorkerID

	healthyAfter := s.now().UTC().Add(-s.heartbeatTTL)
	err = s.store.ReserveResume(
		ctx,
		sandboxID,
		placement.WorkerID,
		s.placementPolicy,
		healthyAfter,
	)
	if errors.Is(err, orchestrator.ErrNoCapacity) && placement.State == "paused" {
		// Its worker is draining, silent or gone: resume it on another one.
		return s.resumeElsewhere(ctx, sandboxID, placement.WorkerID, healthyAfter, &workerID)
	}
	if err != nil {
		return err
	}
	adoption, err := s.store.Adoption(ctx, sandboxID)
	if err != nil {
		return s.cancelResume(ctx, sandboxID, placement.WorkerID, fmt.Errorf("read sandbox for resume: %w", err))
	}

	client := s.workerClient(placement.Endpoint)
	// With the adoption, a worker that no longer holds the sandbox's local copy
	// (it was released after a move that then failed, or its record was lost)
	// restores it from the durable checkpoint instead of failing.
	if err := client.Adopt(ctx, sandboxID, adoption); err != nil {
		// The worker lost the sandbox: no VM runs, nothing can resume it.
		var lost *plane.LostError
		if errors.As(err, &lost) {
			s.markLostAfterWorker(ctx, sandboxID, placement.WorkerID, lost)
			return err
		}
		// A timed-out restore may still have created a running VM. Pause it before
		// returning the compute reservation to avoid an untracked active sandbox.
		// A worker that holds nothing (an adoption that failed) has nothing to
		// pause, and the sandbox stays resumable from its checkpoint.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		cleanupErr := client.Pause(cleanupCtx, sandboxID)
		cancel()
		if errors.Is(cleanupErr, plane.ErrSandboxNotFound) {
			cleanupErr = nil
		}
		if cleanupErr != nil {
			return errors.Join(
				fmt.Errorf("resume sandbox on worker: %w", err),
				fmt.Errorf("resume cleanup failed; capacity remains reserved: %w", cleanupErr),
			)
		}
		// Settle the durable state even if the caller has gone away; a cancelled
		// context here would strand the row in resuming.
		storeCtx, storeCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		cancelErr := s.store.CancelResume(storeCtx, sandboxID, placement.WorkerID)
		storeCancel()
		if cancelErr != nil {
			return errors.Join(
				fmt.Errorf("resume sandbox on worker: %w", err),
				fmt.Errorf("release failed resume reservation: %w", cancelErr),
			)
		}
		return fmt.Errorf("resume sandbox on worker: %w", err)
	}
	storeCtx, storeCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer storeCancel()
	return s.store.UpdatePlacementState(
		storeCtx,
		sandboxID,
		placement.WorkerID,
		[]string{"resuming"},
		"active",
	)
}

// cancelResume returns a reservation that never reached the worker to paused.
func (s *Service) cancelResume(ctx context.Context, sandboxID, workerID string, cause error) error {
	storeCtx, storeCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer storeCancel()
	if err := s.store.CancelResume(storeCtx, sandboxID, workerID); err != nil {
		return errors.Join(cause, fmt.Errorf("release resume reservation: %w", err))
	}
	return cause
}

// resumeElsewhere resumes a paused sandbox on another worker when its own is
// unavailable: the new worker adopts it from its durable checkpoint. If that
// fails the sandbox goes back to its worker, paused, and the caller sees the
// same no-capacity error as before moves existed. *workerID follows the move
// for the lifecycle log.
func (s *Service) resumeElsewhere(ctx context.Context, sandboxID, fromWorkerID string, healthyAfter time.Time, workerID *string) error {
	target, err := s.store.ReserveMove(ctx, sandboxID, fromWorkerID, s.placementPolicy, healthyAfter)
	if err != nil {
		if errors.Is(err, orchestrator.ErrNoCapacity) {
			logOrchestrator(ctx, slog.LevelWarn, "sandbox worker unavailable and no compatible worker to move to",
				"sandbox_id", sandboxID, "from_worker_id", fromWorkerID)
		}
		return err
	}
	*workerID = target.WorkerID
	logOrchestrator(ctx, slog.LevelInfo, "sandbox moving to another worker",
		"sandbox_id", sandboxID, "from_worker_id", fromWorkerID, "to_worker_id", target.WorkerID)

	cancelMove := func(cause error) error {
		storeCtx, storeCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer storeCancel()
		if err := s.store.CancelMove(storeCtx, sandboxID, target.WorkerID, fromWorkerID); err != nil {
			return errors.Join(cause, fmt.Errorf("return sandbox to worker %s: %w", fromWorkerID, err))
		}
		logOrchestrator(ctx, slog.LevelWarn, "sandbox move failed; returned to its worker",
			"sandbox_id", sandboxID, "from_worker_id", fromWorkerID, "to_worker_id", target.WorkerID, "err", cause)
		return errors.Join(orchestrator.ErrNoCapacity, cause)
	}

	adoption, err := s.store.Adoption(ctx, sandboxID)
	if err != nil {
		return cancelMove(fmt.Errorf("read sandbox for move: %w", err))
	}
	adoption.FromWorkerID = fromWorkerID

	client := s.workerClient(target.Endpoint)
	if err := client.Adopt(ctx, sandboxID, adoption); err != nil {
		// A timed-out adoption may still have started a VM: pause it before the
		// sandbox goes back. A worker that holds nothing has nothing to pause.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		cleanupErr := client.Pause(cleanupCtx, sandboxID)
		cancel()
		var lost *plane.LostError
		if cleanupErr != nil && !errors.Is(cleanupErr, plane.ErrSandboxNotFound) && !errors.As(cleanupErr, &lost) {
			return errors.Join(
				fmt.Errorf("move sandbox to worker %s: %w", target.WorkerID, err),
				fmt.Errorf("move cleanup failed; the sandbox stays reserved there: %w", cleanupErr),
			)
		}
		return cancelMove(fmt.Errorf("move sandbox to worker %s: %w", target.WorkerID, err))
	}
	storeCtx, storeCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer storeCancel()
	if err := s.store.UpdatePlacementState(storeCtx, sandboxID, target.WorkerID, []string{"resuming"}, "active"); err != nil {
		return err
	}
	logOrchestrator(ctx, slog.LevelInfo, "sandbox moved to another worker",
		"sandbox_id", sandboxID, "from_worker_id", fromWorkerID, "to_worker_id", target.WorkerID)
	return nil
}

func (s *Service) Destroy(ctx context.Context, sandboxID string) (resultErr error) {
	// Finish even if the caller goes away: stopping between the state change
	// and the worker call leaves the row "destroying" until RetryStuckDestroys.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), destroyTimeout)
	defer cancel()
	startedAt := time.Now()
	workerID := ""
	logOrchestrator(ctx, slog.LevelInfo, "sandbox lifecycle started",
		"operation", "destroy", "sandbox_id", strings.TrimSpace(sandboxID))
	defer func() {
		logLifecycleResult(ctx, "destroy", sandboxID, workerID, startedAt, resultErr)
	}()
	if s.workerClient == nil {
		return errors.New("worker client is not configured")
	}
	placement, ok, err := s.Placement(ctx, sandboxID)
	if err != nil {
		return err
	}
	if !ok {
		return s.store.ReleasePlacement(ctx, sandboxID, "destroyed")
	}
	workerID = placement.WorkerID
	// A paused sandbox has no compute reservation. Keep that state until the
	// final release so the store knows to release only its retained disk.
	if placement.State != "paused" {
		if err := s.store.UpdatePlacementState(
			ctx,
			sandboxID,
			placement.WorkerID,
			[]string{"active", "error", "provisioning", "resuming"},
			"destroying",
		); err != nil {
			return err
		}
	}
	if err := s.workerClient(placement.Endpoint).Destroy(ctx, sandboxID); err != nil &&
		!errors.Is(err, plane.ErrSandboxNotFound) {
		return fmt.Errorf("destroy sandbox on worker: %w", err)
	}
	return s.store.ReleasePlacement(ctx, sandboxID, "destroyed")
}

// RetryStuckDestroys finishes destroys that failed partway. A destroy whose
// worker call failed leaves the row "destroying" and its VM possibly still
// running, holding the worker's capacity. Destroying it again is safe: the row
// is already in that state, and a worker that no longer has the sandbox counts
// as done. olderThan must exceed destroyTimeout so a retry never overlaps a
// destroy still in flight. Only healthy workers' sandboxes are retried; a
// down worker's wait until it heartbeats again. A retried destroy's exit
// reason is unknown (the original is not stored). A paused sandbox whose
// destroy failed stays paused and is not retried: its owner can delete it
// again, and the worker removes it when its pause expires.
//
// It stops starting destroys once ctx is done and returns how many it
// finished; Destroy logs each outcome.
func (s *Service) RetryStuckDestroys(ctx context.Context, olderThan time.Duration) (int, error) {
	ids, err := s.store.ListStuckDestroys(ctx, olderThan, time.Now().Add(-s.heartbeatTTL), stuckDestroyBatch)
	if err != nil {
		return 0, fmt.Errorf("list stuck destroys: %w", err)
	}
	finished := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		if err := s.Destroy(ctx, id); err == nil {
			finished++
		}
	}
	return finished, nil
}

func (s *Service) ReportWorkerState(ctx context.Context, workerID, sandboxID, state string) error {
	workerID = strings.TrimSpace(workerID)
	sandboxID = strings.TrimSpace(sandboxID)
	state = strings.TrimSpace(state)
	if !workerIDPattern.MatchString(workerID) {
		return fmt.Errorf("invalid worker id %q", workerID)
	}
	if sandboxID == "" {
		return errors.New("sandbox id is required")
	}

	var err error
	switch state {
	case "destroyed":
		err = s.store.ReleaseWorkerPlacement(ctx, sandboxID, workerID, "destroyed")
	case "paused":
		err = s.store.PausePlacement(ctx, sandboxID, workerID)
	case "active":
		// A paused sandbox cannot become active until Resume has atomically
		// reacquired compute capacity and moved it to resuming.
		err = s.store.UpdatePlacementState(ctx, sandboxID, workerID, []string{"resuming", "provisioning"}, "active")
	default:
		return fmt.Errorf("invalid worker sandbox state %q", state)
	}
	if err != nil {
		logOrchestrator(ctx, slog.LevelWarn, "worker sandbox state update failed",
			"worker_id", workerID, "sandbox_id", sandboxID, "state", state, "err", err)
		return err
	}
	logOrchestrator(ctx, slog.LevelInfo, "worker sandbox state updated",
		"worker_id", workerID, "sandbox_id", sandboxID, "state", state)
	return nil
}

func logLifecycleResult(
	ctx context.Context,
	operation string,
	sandboxID string,
	workerID string,
	startedAt time.Time,
	err error,
) {
	attributes := []any{
		"operation", operation,
		"sandbox_id", strings.TrimSpace(sandboxID),
		"worker_id", workerID,
		"duration_ms", time.Since(startedAt).Milliseconds(),
	}
	if err != nil {
		attributes = append(attributes, "err", err)
		logOrchestrator(ctx, slog.LevelError, "sandbox lifecycle failed", attributes...)
		return
	}
	logOrchestrator(ctx, slog.LevelInfo, "sandbox lifecycle completed", attributes...)
}

func logOrchestrator(ctx context.Context, level slog.Level, message string, attributes ...any) {
	if requestID := requestIDFromContext(ctx); requestID != "" {
		attributes = append(attributes, "request_id", requestID)
	}
	slog.Log(ctx, level, message, attributes...)
}

func validateEndpoint(endpoint string) error {
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("worker endpoint %q must be an absolute http(s) URL", endpoint)
	}
	return nil
}
