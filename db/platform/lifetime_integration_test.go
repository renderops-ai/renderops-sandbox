package platform

import (
	"context"
	"testing"
	"time"
)

// A moved sandbox's max lifetime is a running time (the worker counts it
// from each start): its own, else the policy's; never derived from
// expires_at, which is when it idle-pauses or, paused, is deleted.
func TestAdoptionMaxLifetime(t *testing.T) {
	client, pool := moveTestClient(t)
	ctx := context.Background()
	addMoveWorker(t, pool, "worker-a", moveClass, moveStore, true, false)
	own := addPausedSandbox(t, pool, "worker-a")
	if _, err := pool.Exec(ctx, `UPDATE sandboxes SET max_lifetime_ms=7200000 WHERE id=$1`, own); err != nil {
		t.Fatal(err)
	}
	legacy := addPausedSandbox(t, pool, "worker-a")
	if _, err := pool.Exec(ctx, `UPDATE execution_policies SET session_max_lifetime_ms=3600000`); err != nil {
		t.Fatal(err)
	}

	for id, want := range map[string]int{own: 7200, legacy: 3600} {
		adoption, err := client.Adoption(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if adoption.MaxLifetimeS != want {
			t.Fatalf("max lifetime = %ds, want %ds", adoption.MaxLifetimeS, want)
		}
	}

	// No policy row either: no limit.
	if _, err := pool.Exec(ctx, `DELETE FROM execution_policies`); err != nil {
		t.Fatal(err)
	}
	adoption, err := client.Adoption(ctx, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if adoption.MaxLifetimeS != 0 {
		t.Fatalf("max lifetime with neither = %ds, want 0 (no limit)", adoption.MaxLifetimeS)
	}
}

// A sandbox's row records the max lifetime it was created with; 0 stores
// NULL (the policy's applies).
func TestInsertSandboxRecordsTheMaxLifetime(t *testing.T) {
	client, pool := moveTestClient(t)
	ctx := context.Background()
	for _, c := range []struct {
		id   string
		ms   int
		want *int64
	}{
		{"3b0f1a52-6d3e-4a71-9c2b-5e7d4f1a8c01", 86400000, ptr(int64(86400000))},
		{"3b0f1a52-6d3e-4a71-9c2b-5e7d4f1a8c02", 0, nil},
	} {
		if err := client.InsertSandbox(ctx, Sandbox{ID: c.id, UserID: "7a2c0f4e-1b7d-4c3e-9a6f-2d4b8e1c7a90", Name: "sandbox",
			State: "scheduling", BillingModel: "payg", Image: "agents", VCPUs: 2, MemoryMB: 4096, DiskGB: 10,
			IdleTimeoutMs: 1200000, MaxLifetimeMs: c.ms}); err != nil {
			t.Fatal(err)
		}
		var got *int64
		if err := pool.QueryRow(ctx, `SELECT max_lifetime_ms FROM sandboxes WHERE id=$1`, c.id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Fatalf("max_lifetime_ms for %d = %v, want %v", c.ms, got, c.want)
		}
	}
}

// Paused, expires_at is when the sandbox is deleted: 7 days after it paused,
// also when a failed resume puts it back (from its original pause).
func TestPausedExpiresAtIsTheDeletion(t *testing.T) {
	client, pool := moveTestClient(t)
	ctx := context.Background()
	addMoveWorker(t, pool, "worker-a", moveClass, moveStore, true, false)
	expires := func(id string) (time.Time, time.Time) {
		t.Helper()
		var pausedAt, expiresAt time.Time
		if err := pool.QueryRow(ctx, `SELECT paused_at, expires_at FROM sandboxes WHERE id=$1`, id).Scan(&pausedAt, &expiresAt); err != nil {
			t.Fatal(err)
		}
		return pausedAt, expiresAt
	}
	week := 7 * 24 * time.Hour

	// A running sandbox pauses.
	running := addOwnedSandbox(t, pool, "7a2c0f4e-1b7d-4c3e-9a6f-2d4b8e1c7a90", "worker-a", "active")
	if err := client.PausePlacement(ctx, running, "worker-a"); err != nil {
		t.Fatal(err)
	}
	pausedAt, expiresAt := expires(running)
	if time.Since(pausedAt) > time.Minute || !expiresAt.Equal(pausedAt.Add(week)) {
		t.Fatalf("paused at %v, expires %v: want expires 7 days after the pause", pausedAt, expiresAt)
	}

	// A resume that failed goes back to paused: 7 days from the first pause,
	// whichever path reports it.
	original := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	for _, back := range []func(string) error{
		func(id string) error { return client.PausePlacement(ctx, id, "worker-a") },
		func(id string) error { return client.CancelResume(ctx, id, "worker-a") },
	} {
		id := addOwnedSandbox(t, pool, "7a2c0f4e-1b7d-4c3e-9a6f-2d4b8e1c7a90", "worker-a", "resuming")
		if _, err := pool.Exec(ctx, `UPDATE sandboxes SET paused_at=$2, expires_at=now() WHERE id=$1`, id, original); err != nil {
			t.Fatal(err)
		}
		if err := back(id); err != nil {
			t.Fatal(err)
		}
		pausedAt, expiresAt := expires(id)
		if !pausedAt.Equal(original) || !expiresAt.Equal(original.Add(week)) {
			t.Fatalf("back to paused: paused at %v, expires %v; want %v and 7 days later", pausedAt, expiresAt, original)
		}
	}
}

// GetSandbox reads a paused sandbox's pause time (the API's expires_at counts
// the deletion from it); an active sandbox has none.
func TestGetSandboxReadsThePauseTime(t *testing.T) {
	client, pool := moveTestClient(t)
	ctx := context.Background()
	addMoveWorker(t, pool, "worker-a", moveClass, moveStore, true, false)
	paused := addPausedSandbox(t, pool, "worker-a")
	var want time.Time
	if err := pool.QueryRow(ctx, `SELECT paused_at FROM sandboxes WHERE id=$1`, paused).Scan(&want); err != nil {
		t.Fatal(err)
	}
	ref, ok, err := client.GetSandbox(ctx, paused)
	if err != nil || !ok {
		t.Fatalf("get paused sandbox: ok=%v err=%v", ok, err)
	}
	if ref.PausedAt == nil || !ref.PausedAt.Equal(want) {
		t.Fatalf("paused at = %v, want %v", ref.PausedAt, want)
	}

	active := addOwnedSandbox(t, pool, "7a2c0f4e-1b7d-4c3e-9a6f-2d4b8e1c7a90", "worker-a", "active")
	ref, ok, err = client.GetSandbox(ctx, active)
	if err != nil || !ok {
		t.Fatalf("get active sandbox: ok=%v err=%v", ok, err)
	}
	if ref.PausedAt != nil {
		t.Fatalf("active sandbox paused at %v, want none", *ref.PausedAt)
	}
}

func ptr[T any](v T) *T { return &v }
