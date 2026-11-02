package platform

import (
	"context"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/metering"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Usage reports are charged as they're stored (AccrueUsageMeters): each
// report pays only for the seconds it adds, priced by billing.RatePerSec at
// payg's current rates, and retries or concurrent reports never pay twice.
func TestUsageMetersChargeOnceAtPaygRates(t *testing.T) {
	url := os.Getenv("USAGE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set USAGE_TEST_DATABASE_URL to a disposable local spawn_usage_test database")
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConnConfig.Host != "127.0.0.1" || cfg.ConnConfig.Database != "spawn_usage_test" {
		t.Fatal("refusing a non-local/non-disposable database")
	}
	admin, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := "usage_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE") }()
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	client := &Client{pool: pool}
	// The columns AccrueUsageMeters reads and writes, as the platform's
	// migrations define them (0029 adds the cost columns).
	if _, err = pool.Exec(ctx, `
		CREATE TABLE profiles(id uuid PRIMARY KEY, balance_usd numeric NOT NULL DEFAULT 0);
		CREATE TABLE sandboxes(id uuid PRIMARY KEY, user_id uuid NOT NULL, host_id text,
			billing_model text NOT NULL DEFAULT 'payg', vcpus integer NOT NULL, memory_mb integer);
		CREATE TABLE pricing_rates(billing_model text NOT NULL, version integer NOT NULL,
			effective_from timestamptz NOT NULL, rate_execution_sec float8 NOT NULL DEFAULT 0,
			rate_vcpu_sec float8 NOT NULL DEFAULT 0, rate_gb_ram_sec float8 NOT NULL DEFAULT 0);
		CREATE TABLE usage_meters(id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			user_id uuid NOT NULL REFERENCES profiles(id) ON DELETE RESTRICT,
			sandbox_id uuid REFERENCES sandboxes(id) ON DELETE SET NULL, billing_model text NOT NULL DEFAULT 'payg',
			bucket timestamptz NOT NULL, vcpu_seconds float8 NOT NULL DEFAULT 0,
			ram_gb_seconds float8 NOT NULL DEFAULT 0, disk_gb_seconds float8 NOT NULL DEFAULT 0,
			runtime_cost_usd float8, cpu_cost_usd float8, ram_cost_usd float8,
			created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (sandbox_id, bucket));
		INSERT INTO pricing_rates VALUES ('payg', 1, '1970-01-01', 0.00002, 0, 0);
		-- Another model's rates: billing charges every account at payg's.
		INSERT INTO pricing_rates VALUES ('pro', 1, '1970-01-01', 0, 1, 1);`); err != nil {
		t.Fatal(err)
	}

	user, poor := uuid.NewString(), uuid.NewString()
	sandbox, small, broke := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err = pool.Exec(ctx, `INSERT INTO profiles VALUES ($1, 10), ($2, 0.0001)`, user, poor); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO sandboxes VALUES ($3, $1, 'w1', 'pro', 2, 2048),
		($4, $1, 'w1', 'payg', 0, 1024), ($5, $2, 'w1', 'payg', 1, 512)`, user, poor, sandbox, small, broke); err != nil {
		t.Fatal(err)
	}
	minute := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	bucket := func(m int) string { return minute.Add(time.Duration(m) * time.Minute).Format(time.RFC3339) }
	report := func(t *testing.T, samples ...metering.Sample) {
		t.Helper()
		if err := client.AccrueUsageMeters(ctx, samples); err != nil {
			t.Fatal(err)
		}
	}
	sample := func(id, worker string, m int, vcpu, ram, disk float64) metering.Sample {
		return metering.Sample{SandboxID: id, WorkerID: worker, Bucket: bucket(m),
			VCPUSeconds: vcpu, RAMGBSeconds: ram, DiskGBSeconds: disk}
	}
	balance := func(t *testing.T, id string) float64 {
		t.Helper()
		var v float64
		if err := pool.QueryRow(ctx, `SELECT balance_usd::float8 FROM profiles WHERE id = $1`, id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	costs := func(t *testing.T, id string, m int) (runtime, cpu, ram float64) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT coalesce(runtime_cost_usd,0), coalesce(cpu_cost_usd,0), coalesce(ram_cost_usd,0)
			FROM usage_meters WHERE sandbox_id = $1 AND bucket = $2`, id, bucket(m)).Scan(&runtime, &cpu, &ram); err != nil {
			t.Fatal(err)
		}
		return runtime, cpu, ram
	}
	near := func(t *testing.T, what string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-12 {
			t.Fatalf("%s = %.12f, want %.12f", what, got, want)
		}
	}

	// Flat rate (payg's, not pro's): 30 s of a 2-vCPU sandbox is 60 vCPU-seconds.
	report(t, sample(sandbox, "w1", 0, 60, 60, 300))
	near(t, "balance after 30 s", balance(t, user), 10-30*0.00002)
	// A retry, and a late report smaller than what's stored, charge nothing.
	report(t, sample(sandbox, "w1", 0, 60, 60, 300))
	report(t, sample(sandbox, "w1", 0, 40, 40, 200))
	near(t, "balance after retries", balance(t, user), 10-30*0.00002)
	// The rest of the minute pays only for the 30 s it adds.
	report(t, sample(sandbox, "w1", 0, 120, 120, 600))
	runtime, cpu, ram := costs(t, sandbox, 0)
	near(t, "minute 0 runtime cost", runtime, 60*0.00002)
	near(t, "minute 0 cpu+ram cost", cpu+ram, 0)
	near(t, "balance after 60 s", balance(t, user), 10-60*0.00002)
	// A paused minute (disk only) and another worker's report cost nothing.
	report(t, sample(sandbox, "w1", 1, 0, 0, 600), sample(sandbox, "w2", 2, 120, 120, 0))
	near(t, "balance after paused minute", balance(t, user), 10-60*0.00002)
	// No vCPUs: running seconds come from memory (1 GiB for 30 s).
	report(t, sample(small, "w1", 0, 0, 30, 0))
	near(t, "balance after memory-only sandbox", balance(t, user), 10-90*0.00002)

	// The balance never goes below zero.
	report(t, sample(broke, "w1", 0, 60, 30, 0))
	near(t, "poor balance", balance(t, poor), 0)

	// Concurrent copies of one new report: the minute is charged once.
	before := balance(t, user)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- client.AccrueUsageMeters(ctx, []metering.Sample{sample(sandbox, "w1", 3, 120, 120, 0)})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	near(t, "balance after 16 concurrent copies", balance(t, user), before-60*0.00002)

	// Two workers charging one user at once (each report inserts new rows, so
	// each holds the foreign key's KEY SHARE on the profile): no deadlock, and
	// every report is charged. 30 rounds of two concurrent reports.
	other := uuid.NewString()
	if _, err = pool.Exec(ctx, `INSERT INTO sandboxes VALUES ($1, $2, 'w2', 'payg', 2, 2048)`, other, user); err != nil {
		t.Fatal(err)
	}
	before = balance(t, user)
	for round := range 30 {
		var both sync.WaitGroup
		failed := make(chan error, 2)
		for _, s := range []metering.Sample{sample(sandbox, "w1", 100+round, 60, 60, 0), sample(other, "w2", 100+round, 60, 60, 0)} {
			both.Add(1)
			go func() {
				defer both.Done()
				failed <- client.AccrueUsageMeters(ctx, []metering.Sample{s})
			}()
		}
		both.Wait()
		close(failed)
		for err := range failed {
			if err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
		}
	}
	near(t, "balance after 30 rounds on two workers", balance(t, user), before-30*2*30*0.00002)

	// Per vCPU and GiB once payg has those rates: 60 s of 2 vCPU and 2 GiB.
	if _, err = pool.Exec(ctx, `INSERT INTO pricing_rates VALUES ('payg', 2, now() - interval '1 second', 0.00002, 0.00001, 0.000002)`); err != nil {
		t.Fatal(err)
	}
	before = balance(t, user)
	report(t, sample(sandbox, "w1", 4, 60, 60, 0))
	runtime, cpu, ram = costs(t, sandbox, 4)
	near(t, "per-resource runtime", runtime, 0)
	near(t, "per-resource cpu", cpu, 60*0.00001)
	near(t, "per-resource ram", ram, 60*0.000002)
	// A price change inside a minute: the seconds already charged keep their
	// price, the new ones pay the new one (back to flat: 30 s more).
	if _, err = pool.Exec(ctx, `INSERT INTO pricing_rates VALUES ('payg', 3, now() - interval '1 second', 0.00002, 0, 0)`); err != nil {
		t.Fatal(err)
	}
	report(t, sample(sandbox, "w1", 4, 120, 120, 0))
	runtime, cpu, ram = costs(t, sandbox, 4)
	near(t, "minute 4 runtime after the change", runtime, 30*0.00002)
	near(t, "minute 4 cpu+ram kept", cpu+ram, 60*0.00001+60*0.000002)
	near(t, "balance after the price change", balance(t, user), before-(60*0.00001+60*0.000002)-30*0.00002)

	// A row metered before charging moved here (no costs) pays only for what's new.
	if _, err = pool.Exec(ctx, `INSERT INTO usage_meters (user_id, sandbox_id, bucket, vcpu_seconds, ram_gb_seconds)
		VALUES ($1, $2, $3, 60, 60)`, user, sandbox, bucket(5)); err != nil {
		t.Fatal(err)
	}
	before = balance(t, user)
	report(t, sample(sandbox, "w1", 5, 120, 120, 0))
	runtime, _, _ = costs(t, sandbox, 5)
	near(t, "legacy row runtime cost", runtime, 30*0.00002)
	near(t, "balance after legacy row", balance(t, user), before-30*0.00002)
}
