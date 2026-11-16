package platform

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
)

// These run on the disposable database of the move tests (moveTestClient).

func setRunningLimit(t *testing.T, pool *pgxpool.Pool, limit int) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `UPDATE execution_policies SET max_sessions=$1 WHERE id='default'`, limit); err != nil {
		t.Fatal(err)
	}
}

// addOwnedSandbox adds a sandbox of owner in state, on host ("" = none).
func addOwnedSandbox(t *testing.T, pool *pgxpool.Pool, owner, host, state string) string {
	t.Helper()
	id := uuid.NewString()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO sandboxes(id, user_id, host_id, state, image, vcpus, memory_mb, disk_gb)
		VALUES ($1, $2, NULLIF($3, ''), $4, 'agents', 2, 4096, 10)`, id, owner, host, state); err != nil {
		t.Fatal(err)
	}
	return id
}

func setState(t *testing.T, pool *pgxpool.Pool, id, state string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `UPDATE sandboxes SET state=$2 WHERE id=$1`, id, state); err != nil {
		t.Fatal(err)
	}
}

// limitRequest is a placement as Provision asks for it: its excluded list is
// never nil (the query reads a nil one as excluding every worker).
var limitRequest = orchestrator.PlacementRequest{Pool: "default", ExcludedWorkerIDs: []string{}}

// Only provisioning, active and resuming sandboxes count, and only the owner's.
func TestRunningSandboxesCountsOnlyTheOwnersRunningOnes(t *testing.T) {
	client, pool := moveTestClient(t)
	addMoveWorker(t, pool, "w1", moveClass, moveStore, true, false)
	setRunningLimit(t, pool, 7)
	owner, other := uuid.NewString(), uuid.NewString()
	for _, state := range []string{"provisioning", "active", "resuming"} {
		addOwnedSandbox(t, pool, owner, "w1", state)
	}
	for _, state := range []string{"scheduling", "paused", "destroying", "destroyed", "error", "lost"} {
		host := "w1"
		if state == "scheduling" || state == "error" {
			host = ""
		}
		addOwnedSandbox(t, pool, owner, host, state)
	}
	addOwnedSandbox(t, pool, other, "w1", "active")

	running, limit, err := client.RunningSandboxes(context.Background(), owner)
	if err != nil {
		t.Fatal(err)
	}
	if running != 3 || limit != 7 {
		t.Fatalf("RunningSandboxes = %d of %d, want 3 of 7", running, limit)
	}
}

// A new sandbox isn't placed while its owner is at the limit; once one of
// them pauses it is.
func TestRunningLimitRefusesPlacement(t *testing.T) {
	client, pool := moveTestClient(t)
	ctx := context.Background()
	healthyAfter := time.Now().Add(-time.Minute)
	addMoveWorker(t, pool, "w1", moveClass, moveStore, true, false)
	setRunningLimit(t, pool, 2)
	owner := uuid.NewString()
	active := addOwnedSandbox(t, pool, owner, "w1", "active")
	addOwnedSandbox(t, pool, owner, "w1", "resuming")
	addOwnedSandbox(t, pool, owner, "w1", "paused")
	addOwnedSandbox(t, pool, owner, "", "scheduling") // another create, not placed yet
	for range 3 {
		addOwnedSandbox(t, pool, uuid.NewString(), "w1", "active") // other owners
	}
	sandbox := addOwnedSandbox(t, pool, owner, "", "scheduling")

	if _, err := client.ReservePlacement(ctx, sandbox, limitRequest, movePolicy, healthyAfter); !errors.Is(err, orchestrator.ErrSandboxLimit) {
		t.Fatalf("placement at the limit = %v, want ErrSandboxLimit", err)
	}
	if host, state := sandboxPlacement(t, pool, sandbox); host != "" || state != "scheduling" {
		t.Fatalf("a refused placement changed the row: %q/%s", host, state)
	}

	setState(t, pool, active, "paused")
	placement, err := client.ReservePlacement(ctx, sandbox, limitRequest, movePolicy, healthyAfter)
	if err != nil {
		t.Fatal(err)
	}
	if placement.WorkerID != "w1" || placement.State != "provisioning" {
		t.Fatalf("placement = %+v, want w1 provisioning", placement)
	}

	// Provisioning counts: the owner is at the limit again.
	next := addOwnedSandbox(t, pool, owner, "", "scheduling")
	if _, err := client.ReservePlacement(ctx, next, limitRequest, movePolicy, healthyAfter); !errors.Is(err, orchestrator.ErrSandboxLimit) {
		t.Fatalf("placement with a provisioning sandbox at the limit = %v, want ErrSandboxLimit", err)
	}
}

// A paused sandbox doesn't resume while its owner is at the limit.
func TestRunningLimitRefusesResume(t *testing.T) {
	client, pool := moveTestClient(t)
	ctx := context.Background()
	healthyAfter := time.Now().Add(-time.Minute)
	addMoveWorker(t, pool, "w1", moveClass, moveStore, true, false)
	setRunningLimit(t, pool, 1)
	owner := uuid.NewString()
	active := addOwnedSandbox(t, pool, owner, "w1", "active")
	paused := addOwnedSandbox(t, pool, owner, "w1", "paused")

	if err := client.ReserveResume(ctx, paused, "w1", movePolicy, healthyAfter); !errors.Is(err, orchestrator.ErrSandboxLimit) {
		t.Fatalf("resume at the limit = %v, want ErrSandboxLimit", err)
	}
	if _, state := sandboxPlacement(t, pool, paused); state != "paused" {
		t.Fatalf("a refused resume left the sandbox %s", state)
	}

	setState(t, pool, active, "paused")
	if err := client.ReserveResume(ctx, paused, "w1", movePolicy, healthyAfter); err != nil {
		t.Fatal(err)
	}
	if _, state := sandboxPlacement(t, pool, paused); state != "resuming" {
		t.Fatalf("resumed sandbox is %s, want resuming", state)
	}
}

// A paused sandbox doesn't move to another worker (a resume there) while its
// owner is at the limit.
func TestRunningLimitRefusesMove(t *testing.T) {
	client, pool := moveTestClient(t)
	ctx := context.Background()
	healthyAfter := time.Now().Add(-time.Minute)
	addMoveWorker(t, pool, "worker-a", moveClass, moveStore, false, false) // down: the source
	addMoveWorker(t, pool, "worker-b", moveClass, moveStore, true, false)
	setRunningLimit(t, pool, 1)
	owner := uuid.NewString()
	active := addOwnedSandbox(t, pool, owner, "worker-b", "active")
	paused := addOwnedSandbox(t, pool, owner, "worker-a", "paused")

	if _, err := client.ReserveMove(ctx, paused, "worker-a", movePolicy, healthyAfter); !errors.Is(err, orchestrator.ErrSandboxLimit) {
		t.Fatalf("move at the limit = %v, want ErrSandboxLimit", err)
	}
	if host, state := sandboxPlacement(t, pool, paused); host != "worker-a" || state != "paused" {
		t.Fatalf("a refused move changed the row: %s/%s", host, state)
	}

	setState(t, pool, active, "paused")
	placement, err := client.ReserveMove(ctx, paused, "worker-a", movePolicy, healthyAfter)
	if err != nil {
		t.Fatal(err)
	}
	if placement.WorkerID != "worker-b" || placement.State != "resuming" {
		t.Fatalf("placement = %+v, want worker-b resuming", placement)
	}
}

// Many creates and resumes of one owner at once never pass the limit
// together.
func TestRunningLimitHoldsUnderConcurrentStarts(t *testing.T) {
	client, pool := moveTestClient(t)
	ctx := context.Background()
	healthyAfter := time.Now().Add(-time.Minute)
	addMoveWorker(t, pool, "w1", moveClass, moveStore, true, false)
	const limit = 3
	setRunningLimit(t, pool, limit)
	owner := uuid.NewString()
	var creates, resumes []string
	for range 15 {
		creates = append(creates, addOwnedSandbox(t, pool, owner, "", "scheduling"))
	}
	for range 5 {
		resumes = append(resumes, addOwnedSandbox(t, pool, owner, "w1", "paused"))
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	started, refused := 0, 0
	tally := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case err == nil:
			started++
		case errors.Is(err, orchestrator.ErrSandboxLimit):
			refused++
		default:
			t.Errorf("start failed: %v", err)
		}
	}
	for _, id := range creates {
		wg.Go(func() {
			_, err := client.ReservePlacement(ctx, id, limitRequest, movePolicy, healthyAfter)
			tally(err)
		})
	}
	for _, id := range resumes {
		wg.Go(func() { tally(client.ReserveResume(ctx, id, "w1", movePolicy, healthyAfter)) })
	}
	wg.Wait()

	if started != limit || refused != len(creates)+len(resumes)-limit {
		t.Fatalf("started %d, refused %d; want %d started", started, refused, limit)
	}
	running, _, err := client.RunningSandboxes(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if running != limit {
		t.Fatalf("%d running after the burst, want %d", running, limit)
	}
}

// Without a policy nothing starts (the control plane can't start without one
// either), and the refusal isn't mistaken for the limit.
func TestRunningLimitWithoutAPolicyStartsNothing(t *testing.T) {
	client, pool := moveTestClient(t)
	ctx := context.Background()
	addMoveWorker(t, pool, "w1", moveClass, moveStore, true, false)
	if _, err := pool.Exec(ctx, `DELETE FROM execution_policies`); err != nil {
		t.Fatal(err)
	}
	sandbox := addOwnedSandbox(t, pool, uuid.NewString(), "", "scheduling")

	_, err := client.ReservePlacement(ctx, sandbox, limitRequest, movePolicy, time.Now().Add(-time.Minute))
	if err == nil || errors.Is(err, orchestrator.ErrSandboxLimit) {
		t.Fatalf("placement without a policy = %v, want a plain error", err)
	}
	if host, state := sandboxPlacement(t, pool, sandbox); host != "" || state != "scheduling" {
		t.Fatalf("a refused placement changed the row: %q/%s", host, state)
	}
}
