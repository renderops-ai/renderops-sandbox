package platform

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
)

// moveTestClient returns a client on a fresh schema of a disposable local
// database holding the columns moves read and write, as the platform's
// migrations define them (0032 adds runtime_class and checkpoint_store, 0036
// the sandbox's model key, 0037 its max lifetime), and
// the policy's running-sandbox limit (100, above what these tests start) and
// its per-account exceptions (platform migration 0033).
func moveTestClient(t *testing.T) (*Client, *pgxpool.Pool) {
	t.Helper()
	url := os.Getenv("MOVE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set MOVE_TEST_DATABASE_URL to a disposable local spawn_move_test database")
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConnConfig.Host != "127.0.0.1" || cfg.ConnConfig.Database != "spawn_move_test" {
		t.Fatal("refusing a non-local/non-disposable database")
	}
	admin, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := "move_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err = pool.Exec(ctx, `
		CREATE TABLE worker_hosts(id text PRIMARY KEY, endpoint text NOT NULL,
			pool text NOT NULL DEFAULT 'default', status text NOT NULL DEFAULT 'registering',
			draining boolean NOT NULL DEFAULT false, allocatable_vcpus integer NOT NULL,
			allocatable_memory_mb integer NOT NULL, allocatable_disk_gb integer NOT NULL,
			max_sandboxes integer NOT NULL, supported_images text[] NOT NULL DEFAULT ARRAY['alpine']::text[],
			reported_vcpus integer NOT NULL DEFAULT 0, reported_memory_mb integer NOT NULL DEFAULT 0,
			capacity_reported_at timestamptz, last_heartbeat_at timestamptz,
			updated_at timestamptz NOT NULL DEFAULT now(),
			runtime_class text NOT NULL DEFAULT '', checkpoint_store text NOT NULL DEFAULT '');
		CREATE TABLE sandboxes(id uuid PRIMARY KEY, user_id uuid NOT NULL,
			host_id text REFERENCES worker_hosts(id) ON DELETE RESTRICT, state text NOT NULL,
			name text NOT NULL DEFAULT '', metadata jsonb,
			billing_model text NOT NULL DEFAULT 'payg', image text NOT NULL DEFAULT 'alpine',
			vcpus integer NOT NULL, memory_mb integer NOT NULL, disk_gb integer NOT NULL,
			internet boolean NOT NULL DEFAULT true, idle_timeout_ms integer NOT NULL DEFAULT 120000,
			created_at timestamptz NOT NULL DEFAULT now(), expires_at timestamptz,
			paused_at timestamptz, last_used_at timestamptz, updated_at timestamptz NOT NULL DEFAULT now(),
			model_key_id uuid, max_lifetime_ms integer, api_key_id uuid, paused_retention_ms integer);
		CREATE TABLE audit_events(scope_type text, scope_id uuid, actor_type text, action text,
			resource_type text, resource_id text, outcome text, metadata jsonb);
		CREATE TABLE execution_policies(id text PRIMARY KEY, max_sessions integer NOT NULL,
			session_max_lifetime_ms integer NOT NULL DEFAULT 86400000);
		INSERT INTO execution_policies(id, max_sessions) VALUES ('default', 100);
		CREATE TABLE account_limits(user_id uuid PRIMARY KEY, unlimited_running boolean NOT NULL DEFAULT false,
			max_running_sandboxes integer CHECK (max_running_sandboxes >= 0), note text NOT NULL DEFAULT '',
			created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now());`); err != nil {
		t.Fatal(err)
	}
	return &Client{pool: pool}, pool
}

const (
	moveClass = "amd64|Intel(R) Xeon(R) Platinum 8375C CPU @ 2.90GHz|Firecracker v1.7.0"
	moveStore = "azure-blob:acct/container/sandbox-checkpoints"
)

// addMoveWorker registers a worker; healthy ones heartbeat now, others an hour ago.
func addMoveWorker(t *testing.T, pool *pgxpool.Pool, id, class, store string, healthy, draining bool) {
	t.Helper()
	heartbeat := time.Now()
	if !healthy {
		heartbeat = heartbeat.Add(-time.Hour)
	}
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO worker_hosts(id, endpoint, status, draining, allocatable_vcpus, allocatable_memory_mb,
			allocatable_disk_gb, max_sandboxes, supported_images, capacity_reported_at, last_heartbeat_at,
			runtime_class, checkpoint_store)
		VALUES ($1, 'http://'||$1||':9876', 'active', $2, 64, 262144, 2000, 100, ARRAY['alpine','agents'],
			$3, $3, $4, $5)`, id, draining, heartbeat, class, store); err != nil {
		t.Fatal(err)
	}
}

func addPausedSandbox(t *testing.T, pool *pgxpool.Pool, host string) string {
	t.Helper()
	id := uuid.NewString()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO sandboxes(id, user_id, host_id, state, image, vcpus, memory_mb, disk_gb, internet,
			idle_timeout_ms, created_at, expires_at, paused_at)
		VALUES ($1, $2, $3, 'paused', 'agents', 2, 4096, 10, false, 300000,
			'2026-11-14T10:00:00Z', '2026-11-15T10:00:00Z', now())`, id, uuid.NewString(), host); err != nil {
		t.Fatal(err)
	}
	return id
}

func sandboxPlacement(t *testing.T, pool *pgxpool.Pool, id string) (host, state string) {
	t.Helper()
	var h *string
	if err := pool.QueryRow(context.Background(), `SELECT host_id, state FROM sandboxes WHERE id=$1`, id).Scan(&h, &state); err != nil {
		t.Fatal(err)
	}
	if h != nil {
		host = *h
	}
	return host, state
}

var movePolicy = orchestrator.PlacementPolicy{CPUOvercommitRatio: 1, MemoryOvercommitRatio: 1}

// A paused sandbox moves only to a healthy, non-draining worker of the same
// runtime class and checkpoint store, and a cancelled move puts it back.
func TestReserveMoveChoosesOnlyACompatibleWorker(t *testing.T) {
	client, pool := moveTestClient(t)
	ctx := context.Background()
	healthyAfter := time.Now().Add(-time.Minute)
	addMoveWorker(t, pool, "worker-a", moveClass, moveStore, false, false)                                 // down: the source
	addMoveWorker(t, pool, "worker-cpu", "amd64|AMD EPYC 9V74|Firecracker v1.7.0", moveStore, true, false) // other CPU
	addMoveWorker(t, pool, "worker-store", moveClass, "azure-blob:other/c/p", true, false)                 // other store
	addMoveWorker(t, pool, "worker-drain", moveClass, moveStore, true, true)                               // draining
	addMoveWorker(t, pool, "worker-stale", moveClass, moveStore, false, false)                             // silent
	sandbox := addPausedSandbox(t, pool, "worker-a")

	if _, err := client.ReserveMove(ctx, sandbox, "worker-a", movePolicy, healthyAfter); !errors.Is(err, orchestrator.ErrNoCapacity) {
		t.Fatalf("move with no compatible worker = %v, want ErrNoCapacity", err)
	}
	if host, state := sandboxPlacement(t, pool, sandbox); host != "worker-a" || state != "paused" {
		t.Fatalf("a refused move changed the row: %s/%s", host, state)
	}

	addMoveWorker(t, pool, "worker-b", moveClass, moveStore, true, false)
	placement, err := client.ReserveMove(ctx, sandbox, "worker-a", movePolicy, healthyAfter)
	if err != nil {
		t.Fatal(err)
	}
	if placement.WorkerID != "worker-b" || placement.Endpoint != "http://worker-b:9876" || placement.State != "resuming" {
		t.Fatalf("placement = %+v, want worker-b resuming", placement)
	}
	if host, state := sandboxPlacement(t, pool, sandbox); host != "worker-b" || state != "resuming" {
		t.Fatalf("row after move = %s/%s, want worker-b/resuming", host, state)
	}

	// The old worker's reports no longer apply: this is what keeps it from
	// deleting the checkpoint the new worker owns.
	if err := client.ReleaseWorkerPlacement(ctx, sandbox, "worker-a", "destroyed"); !errors.Is(err, orchestrator.ErrInvalidState) {
		t.Fatalf("old worker's destroy report = %v, want ErrInvalidState", err)
	}
	moved, err := client.ListMovedAway(ctx, "worker-a", []string{sandbox, uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(moved, []string{sandbox}) {
		t.Fatalf("moved away from worker-a = %v, want [%s]", moved, sandbox)
	}
	if moved, _ := client.ListMovedAway(ctx, "worker-b", []string{sandbox}); len(moved) != 0 {
		t.Fatalf("the new owner was told to release %v", moved)
	}

	if err := client.CancelMove(ctx, sandbox, "worker-b", "worker-a"); err != nil {
		t.Fatal(err)
	}
	if err := client.CancelMove(ctx, sandbox, "worker-b", "worker-a"); err != nil {
		t.Fatalf("second cancel = %v, want no-op", err)
	}
	if host, state := sandboxPlacement(t, pool, sandbox); host != "worker-a" || state != "paused" {
		t.Fatalf("row after cancel = %s/%s, want worker-a/paused", host, state)
	}
}

// Concurrent resumes of one sandbox move it exactly once.
func TestReserveMoveIsExclusive(t *testing.T) {
	client, pool := moveTestClient(t)
	healthyAfter := time.Now().Add(-time.Minute)
	addMoveWorker(t, pool, "worker-a", moveClass, moveStore, false, false)
	for _, id := range []string{"worker-b", "worker-c", "worker-d"} {
		addMoveWorker(t, pool, id, moveClass, moveStore, true, false)
	}
	sandbox := addPausedSandbox(t, pool, "worker-a")

	const attempts = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	var won []string
	var unexpected []error
	for range attempts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			placement, err := client.ReserveMove(context.Background(), sandbox, "worker-a", movePolicy, healthyAfter)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				won = append(won, placement.WorkerID)
			case !errors.Is(err, orchestrator.ErrInvalidState):
				unexpected = append(unexpected, err)
			}
		}()
	}
	wg.Wait()
	if len(unexpected) > 0 {
		t.Fatalf("unexpected errors: %v", unexpected)
	}
	if len(won) != 1 {
		t.Fatalf("%d moves succeeded (%v), want exactly 1", len(won), won)
	}
	if host, state := sandboxPlacement(t, pool, sandbox); host != won[0] || state != "resuming" {
		t.Fatalf("row = %s/%s, want %s/resuming", host, state, won[0])
	}
}

// Only a paused sandbox moves, and never from a worker that registered no
// runtime class (it predates moves).
func TestReserveMoveRefusesWhatCannotMove(t *testing.T) {
	client, pool := moveTestClient(t)
	ctx := context.Background()
	healthyAfter := time.Now().Add(-time.Minute)
	addMoveWorker(t, pool, "worker-old", "", "", false, false)
	addMoveWorker(t, pool, "worker-a", moveClass, moveStore, false, false)
	addMoveWorker(t, pool, "worker-b", moveClass, moveStore, true, false)

	fromOld := addPausedSandbox(t, pool, "worker-old")
	if _, err := client.ReserveMove(ctx, fromOld, "worker-old", movePolicy, healthyAfter); !errors.Is(err, orchestrator.ErrNoCapacity) {
		t.Fatalf("move from a classless worker = %v, want ErrNoCapacity", err)
	}
	active := addPausedSandbox(t, pool, "worker-a")
	if _, err := pool.Exec(ctx, `UPDATE sandboxes SET state='active' WHERE id=$1`, active); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ReserveMove(ctx, active, "worker-a", movePolicy, healthyAfter); !errors.Is(err, orchestrator.ErrInvalidState) {
		t.Fatalf("move of an active sandbox = %v, want ErrInvalidState", err)
	}
	elsewhere := addPausedSandbox(t, pool, "worker-b")
	if _, err := client.ReserveMove(ctx, elsewhere, "worker-a", movePolicy, healthyAfter); !errors.Is(err, orchestrator.ErrInvalidState) {
		t.Fatalf("move from a worker that doesn't hold it = %v, want ErrInvalidState", err)
	}
}

// The adoption carries the sandbox's own settings; a row from before
// sandboxes.max_lifetime_ms gets the policy's max lifetime (86400 s here).
func TestAdoptionReadsTheSandbox(t *testing.T) {
	client, pool := moveTestClient(t)
	addMoveWorker(t, pool, "worker-a", moveClass, moveStore, true, false)
	sandbox := addPausedSandbox(t, pool, "worker-a")

	adoption, err := client.Adoption(context.Background(), sandbox)
	if err != nil {
		t.Fatal(err)
	}
	if adoption.Image != "agents" || adoption.BillingModel != "payg" || adoption.VCPUs != 2 ||
		adoption.MemoryMB != 4096 || adoption.DiskGB != 10 || adoption.Internet || adoption.IdleTimeoutS != 300 {
		t.Fatalf("adoption = %+v", adoption)
	}
	if want := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC); !adoption.CreatedAt.Equal(want) || adoption.MaxLifetimeS != 86400 {
		t.Fatalf("lifetime = %v + %ds, want %v + 86400s", adoption.CreatedAt, adoption.MaxLifetimeS, want)
	}
	if _, err := client.Adoption(context.Background(), uuid.NewString()); !errors.Is(err, orchestrator.ErrSandboxNotFound) {
		t.Fatalf("adoption of a missing sandbox = %v, want ErrSandboxNotFound", err)
	}
}

// Registration records what decides where a worker's sandboxes can move.
func TestRegisterWorkerRecordsRuntimeClass(t *testing.T) {
	client, pool := moveTestClient(t)
	registration := orchestrator.WorkerRegistration{
		ID: "worker-a", Endpoint: "http://worker-a:9876", Pool: "default",
		AllocatableVCPUs: 64, AllocatableMemoryMB: 262144, AllocatableDiskGB: 2000, MaxSandboxes: 100,
		SupportedImages: []string{"alpine"}, RuntimeClass: moveClass, CheckpointStore: moveStore,
	}
	for range 2 { // insert, then the upsert path
		if err := client.RegisterWorker(context.Background(), registration, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	var class, store string
	if err := pool.QueryRow(context.Background(), `SELECT runtime_class, checkpoint_store FROM worker_hosts WHERE id='worker-a'`).
		Scan(&class, &store); err != nil {
		t.Fatal(err)
	}
	if class != moveClass || store != moveStore {
		t.Fatalf("stored %q / %q", class, store)
	}
}

// Before the platform migration adding runtime_class, workers still register
// and nothing moves, so the backend can deploy first.
func TestRegisterWorkerBeforeTheMigration(t *testing.T) {
	client, pool := moveTestClient(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `ALTER TABLE worker_hosts DROP COLUMN runtime_class, DROP COLUMN checkpoint_store`); err != nil {
		t.Fatal(err)
	}
	registration := orchestrator.WorkerRegistration{
		ID: "worker-a", Endpoint: "http://worker-a:9876", Pool: "default",
		AllocatableVCPUs: 64, AllocatableMemoryMB: 262144, AllocatableDiskGB: 2000, MaxSandboxes: 100,
		SupportedImages: []string{"alpine"}, RuntimeClass: moveClass, CheckpointStore: moveStore,
	}
	for range 2 {
		if err := client.RegisterWorker(ctx, registration, time.Now()); err != nil {
			t.Fatalf("register without the new columns: %v", err)
		}
	}
	sandbox := addPausedSandbox(t, pool, "worker-a")
	if _, err := client.ReserveMove(ctx, sandbox, "worker-a", movePolicy, time.Now().Add(-time.Minute)); !errors.Is(err, orchestrator.ErrNoCapacity) {
		t.Fatalf("move before the migration = %v, want ErrNoCapacity", err)
	}
}
