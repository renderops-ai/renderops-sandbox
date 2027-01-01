package platform

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// ReserveMove moves a paused sandbox whose worker is unavailable to another
// worker that can restore its checkpoint: same pool, same runtime class (CPU
// model and Firecracker version) and same checkpoint store, healthy, not
// draining, serving the sandbox's image and big enough for it. One
// transaction re-points the placement and marks it resuming, so two workers
// never own the sandbox at once. ErrNoCapacity: no such worker.
func (c *Client) ReserveMove(
	ctx context.Context,
	sandboxID, fromWorkerID string,
	policy orchestrator.PlacementPolicy,
	healthyAfter time.Time,
) (orchestrator.Placement, error) {
	tx, err := c.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return orchestrator.Placement{}, fmt.Errorf("begin move reservation: %w", err)
	}
	defer tx.Rollback(ctx)

	var currentWorkerID *string
	var currentState, image string
	var vcpus, memoryMB, diskGB int
	err = tx.QueryRow(ctx, `
		SELECT host_id, state, vcpus, memory_mb, disk_gb, COALESCE(image,'alpine')
		FROM sandboxes
		WHERE id=$1::uuid
		FOR UPDATE`,
		sandboxID,
	).Scan(&currentWorkerID, &currentState, &vcpus, &memoryMB, &diskGB, &image)
	if errors.Is(err, pgx.ErrNoRows) {
		return orchestrator.Placement{}, orchestrator.ErrSandboxNotFound
	}
	if err != nil {
		return orchestrator.Placement{}, fmt.Errorf("lock sandbox for move: %w", err)
	}
	if currentWorkerID == nil || *currentWorkerID != fromWorkerID || currentState != "paused" {
		return orchestrator.Placement{}, orchestrator.ErrInvalidState
	}
	if err := enforceRunningLimit(ctx, tx, sandboxID); err != nil {
		return orchestrator.Placement{}, err
	}

	var pool, runtimeClass, checkpointStore string
	err = tx.QueryRow(ctx, `
		SELECT pool, runtime_class, checkpoint_store
		FROM worker_hosts
		WHERE id=$1`,
		fromWorkerID,
	).Scan(&pool, &runtimeClass, &checkpointStore)
	if errors.Is(err, pgx.ErrNoRows) {
		return orchestrator.Placement{}, orchestrator.ErrWorkerNotFound
	}
	if isUndefinedColumn(err) {
		// Before the platform migration adding runtime_class: nothing moves.
		return orchestrator.Placement{}, orchestrator.ErrNoCapacity
	}
	if err != nil {
		return orchestrator.Placement{}, fmt.Errorf("read worker for move: %w", err)
	}
	// A worker that registered no class (or no store) predates moves, or
	// couldn't tell its CPU: nothing it paused can move.
	if runtimeClass == "" || checkpointStore == "" {
		return orchestrator.Placement{}, orchestrator.ErrNoCapacity
	}

	placement := orchestrator.Placement{SandboxID: sandboxID, State: "resuming"}
	err = tx.QueryRow(ctx, `
		WITH sampled AS (
			SELECT id, endpoint,
			       (reported_vcpus+$3)::double precision /
			         GREATEST(1, FLOOR(allocatable_vcpus*$6)) AS cpu_score,
			       (reported_memory_mb+$4)::double precision /
			         GREATEST(1, FLOOR(allocatable_memory_mb*$7)) AS memory_score
			FROM worker_hosts
			WHERE pool=$1
			  AND status='active'
			  AND NOT draining
			  AND last_heartbeat_at >= $2
			  AND capacity_reported_at >= $2
			  AND FLOOR(allocatable_vcpus*$6) >= $3
			  AND FLOOR(allocatable_memory_mb*$7) >= $4
			  AND allocatable_disk_gb >= $5
			  AND $8 = ANY(supported_images)
			  AND max_sandboxes >= 1
			  AND id <> $9
			  AND runtime_class = $10
			  AND checkpoint_store = $11
			ORDER BY random()
			LIMIT $12
		)
		SELECT id, endpoint
		FROM sampled
		ORDER BY GREATEST(cpu_score,memory_score), random()
		LIMIT 1`,
		pool,
		healthyAfter,
		vcpus,
		memoryMB,
		diskGB,
		policy.CPUOvercommitRatio,
		policy.MemoryOvercommitRatio,
		image,
		fromWorkerID,
		runtimeClass,
		checkpointStore,
		bestOfKSampleSize,
	).Scan(&placement.WorkerID, &placement.Endpoint)
	if errors.Is(err, pgx.ErrNoRows) {
		return orchestrator.Placement{}, orchestrator.ErrNoCapacity
	}
	if err != nil {
		return orchestrator.Placement{}, fmt.Errorf("select worker for move: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE sandboxes
		SET host_id=$2, state='resuming', updated_at=now()
		WHERE id=$1::uuid`,
		sandboxID,
		placement.WorkerID,
	); err != nil {
		return orchestrator.Placement{}, fmt.Errorf("move sandbox placement: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return orchestrator.Placement{}, fmt.Errorf("commit move reservation: %w", err)
	}
	return placement, nil
}

// CancelMove returns a sandbox whose move to toWorkerID failed to fromWorkerID,
// paused, after the new worker confirmed it runs no VM for it.
func (c *Client) CancelMove(ctx context.Context, sandboxID, toWorkerID, fromWorkerID string) error {
	tx, err := c.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin move cancellation: %w", err)
	}
	defer tx.Rollback(ctx)

	var currentWorkerID *string
	var currentState string
	err = tx.QueryRow(ctx, `
		SELECT host_id, state
		FROM sandboxes
		WHERE id=$1::uuid
		FOR UPDATE`,
		sandboxID,
	).Scan(&currentWorkerID, &currentState)
	if errors.Is(err, pgx.ErrNoRows) {
		return orchestrator.ErrSandboxNotFound
	}
	if err != nil {
		return fmt.Errorf("lock sandbox for move cancellation: %w", err)
	}
	if currentWorkerID != nil && *currentWorkerID == fromWorkerID && currentState == "paused" {
		return tx.Commit(ctx) // already cancelled
	}
	// paused: the new worker's cleanup reported it paused before this ran.
	if currentWorkerID == nil || *currentWorkerID != toWorkerID ||
		(currentState != "resuming" && currentState != "paused") {
		return orchestrator.ErrInvalidState
	}
	if _, err := tx.Exec(ctx, `
		UPDATE sandboxes
		SET host_id=$2, state='paused', updated_at=now()
		WHERE id=$1::uuid`,
		sandboxID,
		fromWorkerID,
	); err != nil {
		return fmt.Errorf("return sandbox to its worker: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit move cancellation: %w", err)
	}
	return nil
}

// Adoption is what a worker needs, besides the checkpoint, to take over a
// paused sandbox: its owner, image, size, network, timeouts and lifetime.
func (c *Client) Adoption(ctx context.Context, sandboxID string) (plane.Adoption, error) {
	var adoption plane.Adoption
	var idleTimeoutMS int64
	// The longest it runs before it pauses (counted from each start, so the
	// move's resume starts it again): its own, else the policy's for rows
	// from before sandboxes.max_lifetime_ms. Not expires_at: that is when
	// it idle-pauses or, paused, is deleted.
	var maxLifetimeMS *int64
	// Its own paused retention; NULL (the default) stays 0 for the worker.
	var pausedRetentionMS *int64
	err := c.pool.QueryRow(ctx, `
		SELECT s.user_id::text, COALESCE(s.image,'alpine'), s.billing_model, s.vcpus, s.memory_mb, s.disk_gb,
		       s.internet, s.idle_timeout_ms, s.created_at,
		       COALESCE(s.max_lifetime_ms, (SELECT p.session_max_lifetime_ms FROM execution_policies p WHERE p.id='default'))::bigint,
		       s.paused_retention_ms::bigint
		FROM sandboxes s
		WHERE s.id=$1::uuid`,
		sandboxID,
	).Scan(&adoption.UserID, &adoption.Image, &adoption.BillingModel, &adoption.VCPUs,
		&adoption.MemoryMB, &adoption.DiskGB, &adoption.Internet, &idleTimeoutMS,
		&adoption.CreatedAt, &maxLifetimeMS, &pausedRetentionMS)
	if errors.Is(err, pgx.ErrNoRows) {
		return plane.Adoption{}, orchestrator.ErrSandboxNotFound
	}
	if err != nil {
		return plane.Adoption{}, fmt.Errorf("read sandbox for adoption: %w", err)
	}
	adoption.IdleTimeoutS = int(idleTimeoutMS / 1000)
	if maxLifetimeMS != nil && *maxLifetimeMS > 0 {
		// At least a second: 0 is no limit.
		adoption.MaxLifetimeS = max(1, int(*maxLifetimeMS/1000))
	}
	if pausedRetentionMS != nil && *pausedRetentionMS > 0 {
		adoption.PausedRetentionS = max(1, int(*pausedRetentionMS/1000))
	}
	return adoption, nil
}

// ListMovedAway returns the sandboxes among ids that are placed on a worker
// other than workerID: they moved, and workerID's copies are stale.
func (c *Client) ListMovedAway(ctx context.Context, workerID string, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := c.pool.Query(ctx, `
		SELECT id::text
		FROM sandboxes
		WHERE id = ANY($2::uuid[])
		  AND host_id IS NOT NULL
		  AND host_id <> $1`,
		workerID,
		ids,
	)
	if err != nil {
		return nil, fmt.Errorf("list sandboxes moved away from worker: %w", err)
	}
	moved, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read sandboxes moved away from worker: %w", err)
	}
	return moved, nil
}
