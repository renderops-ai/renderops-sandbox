package platform

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The hourly activity rollup counts each sandbox's creation and first exit
// once, in its hour, takes each hour's census, and skips what it can't store.
func TestActivityRollupCountsEachEventOnce(t *testing.T) {
	url := os.Getenv("ACTIVITY_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set ACTIVITY_TEST_DATABASE_URL to a disposable local spawn_activity_test database")
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConnConfig.Host != "127.0.0.1" || cfg.ConnConfig.Database != "spawn_activity_test" {
		t.Fatal("refusing a non-local/non-disposable database")
	}
	admin, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := "activity_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE") }()
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	// A half-hour time zone: the hours must still be UTC hours.
	cfg.ConnConfig.RuntimeParams["timezone"] = "Asia/Kolkata"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	client := &Client{pool: pool}
	// The columns the rollup reads, and the tables of platform migration 0030.
	if _, err = pool.Exec(ctx, `
		CREATE TABLE profiles(id uuid PRIMARY KEY);
		CREATE TABLE sandboxes(id uuid PRIMARY KEY, user_id uuid NOT NULL, state text NOT NULL,
			created_at timestamptz NOT NULL, updated_at timestamptz NOT NULL, paused_at timestamptz);
		CREATE TABLE audit_events(id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			scope_type text NOT NULL DEFAULT 'personal', scope_id uuid NOT NULL, action text NOT NULL,
			resource_type text NOT NULL, resource_id text, outcome text NOT NULL DEFAULT 'success',
			metadata jsonb NOT NULL DEFAULT '{}', created_at timestamptz NOT NULL DEFAULT now());
		CREATE TABLE sandbox_activity_hourly(
			user_id uuid NOT NULL REFERENCES profiles(id) ON DELETE CASCADE, hour timestamptz NOT NULL,
			running integer NOT NULL DEFAULT 0, sleeping integer NOT NULL DEFAULT 0,
			created integer NOT NULL DEFAULT 0, exits_deleted integer NOT NULL DEFAULT 0,
			exits_max_lifetime integer NOT NULL DEFAULT 0, exits_paused_expired integer NOT NULL DEFAULT 0,
			exits_unknown integer NOT NULL DEFAULT 0,
			lifetime_hist integer[] NOT NULL DEFAULT array_fill(0, ARRAY[108]),
			startup_hist integer[] NOT NULL DEFAULT array_fill(0, ARRAY[108]),
			PRIMARY KEY (user_id, hour));
		CREATE TABLE sandbox_activity_rollup(id integer PRIMARY KEY CHECK (id = 1),
			processed_until timestamptz NOT NULL);`); err != nil {
		t.Fatal(err)
	}

	user, other, gone := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err = pool.Exec(ctx, `INSERT INTO profiles VALUES ($1), ($2)`, user, other); err != nil {
		t.Fatal(err)
	}
	// Two days back: the rollup stops at transactions still open, dated by
	// the real clock, so the test's timeline must be in the past.
	var dbNow time.Time
	if err = pool.QueryRow(ctx, `SELECT now()`).Scan(&dbNow); err != nil {
		t.Fatal(err)
	}
	day := dbNow.UTC().Truncate(24 * time.Hour).Add(-48 * time.Hour)
	at := func(clock string) time.Time {
		d, err := time.ParseDuration(strings.Replace(clock, ":", "h", 1) + "m")
		if err != nil {
			t.Fatal(err)
		}
		return day.Add(d)
	}
	sandbox := func(owner, state, created, updated string, pausedAt *time.Time) string {
		id := uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO sandboxes VALUES ($1, $2, $3, $4, $5, $6)`,
			id, owner, state, at(created), at(updated), pausedAt); err != nil {
			t.Fatal(err)
		}
		return id
	}
	event := func(owner, action, id, clock, metadata string) {
		if _, err := pool.Exec(ctx, `INSERT INTO audit_events (scope_id, action, resource_type, resource_id, metadata, created_at)
			VALUES ($1, $2, 'sandbox', $3, $4::jsonb, $5)`, owner, action, id, metadata, at(clock)); err != nil {
			t.Fatal(err)
		}
	}
	paused := at("11:30")
	// Deleted at 10:20 after 15 min: the API's destroyed event comes with the exit.
	s1 := sandbox(user, "destroyed", "10:05", "10:20", nil)
	event(user, "sandbox.created", s1, "10:05", `{"startup_duration_ms": 1500}`)
	event(user, "sandbox.destroyed", s1, "10:19", `{}`)
	event(user, "sandbox.exited", s1, "10:20", `{"exit_reason": "deleted"}`)
	// Running at 11:00, paused at 11:30: sleeping at 12:00.
	s2 := sandbox(user, "paused", "10:50", "11:30", &paused)
	event(user, "sandbox.created", s2, "10:50", `{"startup_duration_ms": 250}`)
	// Lost at 11:10, created without a startup time.
	s3 := sandbox(user, "lost", "09:30", "11:10", nil)
	event(user, "sandbox.created", s3, "09:30", `{}`)
	event(user, "sandbox.lost", s3, "11:10", `{"reason": "not_on_worker"}`)
	// Reached its max lifetime at 11:45; a second exit event counts once.
	s4 := sandbox(user, "destroyed", "11:40", "11:45", nil)
	event(user, "sandbox.created", s4, "11:40", `{"startup_duration_ms": 2000}`)
	event(user, "sandbox.exited", s4, "11:45", `{"exit_reason": "max_lifetime"}`)
	event(user, "sandbox.exited", s4, "11:46", `{"exit_reason": "deleted"}`)
	// Created at 12:30 with no audit event (as an agent session's sandbox is).
	sandbox(user, "active", "12:30", "12:30", nil)
	// Another account's sandbox, and one whose account is gone.
	s5 := sandbox(other, "active", "12:10", "12:10", nil)
	event(other, "sandbox.created", s5, "12:10", `{"startup_duration_ms": 500}`)
	s6 := sandbox(gone, "active", "12:20", "12:20", nil)
	event(gone, "sandbox.created", s6, "12:20", `{"startup_duration_ms": 500}`)

	roll := func(t *testing.T, now time.Time) {
		t.Helper()
		for range 2000 {
			caughtUp, err := client.rollActivitySlice(ctx, now, activitySlice)
			if err != nil {
				t.Fatal(err)
			}
			if caughtUp {
				return
			}
		}
		t.Fatal("the rollup never caught up")
	}
	type row struct {
		running, sleeping, created, deleted, maxLifetime, pausedExpired, unknown int
		lifetime, startup                                                        map[int]int
	}
	read := func(t *testing.T, owner, clock string) row {
		t.Helper()
		var r row
		var lifetime, startup []int32
		err := pool.QueryRow(ctx, `SELECT running, sleeping, created, exits_deleted, exits_max_lifetime,
			exits_paused_expired, exits_unknown, lifetime_hist, startup_hist
			FROM sandbox_activity_hourly WHERE user_id = $1 AND hour = $2`, owner, at(clock)).Scan(
			&r.running, &r.sleeping, &r.created, &r.deleted, &r.maxLifetime, &r.pausedExpired, &r.unknown,
			&lifetime, &startup)
		if err != nil {
			t.Fatalf("%s %s: %v", owner, clock, err)
		}
		sparse := func(hist []int32) map[int]int {
			if len(hist) != activityBuckets {
				t.Fatalf("histogram of %d buckets", len(hist))
			}
			m := map[int]int{}
			for i, n := range hist {
				if n != 0 {
					m[i] = int(n)
				}
			}
			return m
		}
		r.lifetime, r.startup = sparse(lifetime), sparse(startup)
		return r
	}
	check := func(t *testing.T, what string, got, want row) {
		t.Helper()
		equal := func(a, b map[int]int) bool {
			if len(a) != len(b) {
				return false
			}
			for k, v := range a {
				if b[k] != v {
					return false
				}
			}
			return true
		}
		if got.running != want.running || got.sleeping != want.sleeping || got.created != want.created ||
			got.deleted != want.deleted || got.maxLifetime != want.maxLifetime ||
			got.pausedExpired != want.pausedExpired || got.unknown != want.unknown ||
			!equal(got.lifetime, want.lifetime) || !equal(got.startup, want.startup) {
			t.Fatalf("%s = %+v, want %+v", what, got, want)
		}
	}
	// Buckets: 12 a decade from 1 ms, floor(12·log10(seconds / 1 ms)).
	expect := func(t *testing.T, otherNoon row) {
		t.Helper()
		check(t, "09:00", read(t, user, "09:00"), row{created: 1})
		check(t, "10:00", read(t, user, "10:00"), row{running: 1, created: 2, deleted: 1,
			lifetime: map[int]int{71: 1}, startup: map[int]int{38: 1, 28: 1}})
		check(t, "11:00", read(t, user, "11:00"), row{running: 2, created: 1, maxLifetime: 1, unknown: 1,
			lifetime: map[int]int{81: 1, 65: 1}, startup: map[int]int{39: 1}})
		check(t, "12:00", read(t, user, "12:00"), row{sleeping: 1, created: 1})
		check(t, "other 12:00", read(t, other, "12:00"), otherNoon)
		var stored int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM sandbox_activity_hourly WHERE user_id = $1`, gone).Scan(&stored); err != nil || stored != 0 {
			t.Fatalf("rows for an account that's gone: %d (%v)", stored, err)
		}
	}

	// Two control planes at once: one rolls, the other skips; each event counts once.
	now := at("12:40")
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); roll(t, now) }()
	}
	wg.Wait()
	beforeExit := row{created: 1, startup: map[int]int{32: 1}}
	expect(t, beforeExit)
	// Rolling again reads nothing new.
	roll(t, now)
	expect(t, beforeExit)

	// Later: the other account's sandbox is deleted at 12:50 after 40 min.
	if _, err = pool.Exec(ctx, `UPDATE sandboxes SET state = 'destroyed', updated_at = $2 WHERE id = $1`, s5, at("12:50")); err != nil {
		t.Fatal(err)
	}
	event(other, "sandbox.exited", s5, "12:50", `{"exit_reason": "deleted"}`)
	roll(t, at("13:05"))
	expect(t, row{created: 1, deleted: 1, lifetime: map[int]int{76: 1}, startup: map[int]int{32: 1}})

	// An exit whose transaction is still open when the rollup runs (its
	// event is dated the transaction's start) is counted once it commits.
	// The rollup carries on from a minute ago on the database's clock.
	if _, err = pool.Exec(ctx, `UPDATE sandbox_activity_rollup SET processed_until = now() - interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	late := uuid.NewString()
	if _, err = pool.Exec(ctx, `INSERT INTO sandboxes VALUES ($1, $2, 'destroyed', now() - interval '5 minutes', now(), NULL)`, late, user); err != nil {
		t.Fatal(err)
	}
	open, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer open.Rollback(ctx)
	if _, err = open.Exec(ctx, `INSERT INTO audit_events (scope_id, action, resource_type, resource_id, metadata)
		VALUES ($1, 'sandbox.exited', 'sandbox', $2, '{"exit_reason": "paused_expired"}')`, user, late); err != nil {
		t.Fatal(err)
	}
	pausedExpired := func(t *testing.T) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT coalesce(sum(exits_paused_expired), 0) FROM sandbox_activity_hourly
			WHERE user_id = $1 AND hour > now() - interval '1 day'`, user).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	roll(t, time.Now().Add(2*time.Minute))
	if n := pausedExpired(t); n != 0 {
		t.Fatalf("counted %d exits from a transaction still open", n)
	}
	if err = open.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	roll(t, time.Now().Add(2*time.Minute))
	if n := pausedExpired(t); n != 1 {
		t.Fatalf("exits after the late commit = %d, want 1", n)
	}

	// Rows past retention go.
	if err = client.pruneActivity(ctx, at("12:00").Add(activityRetention).Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	var left int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM sandbox_activity_hourly WHERE hour < $1`, at("12:00")).Scan(&left); err != nil || left != 0 {
		t.Fatalf("rows past retention left: %d (%v)", left, err)
	}
}
