package platform

import (
	"context"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/renderops-ai/renderops-sandbox/shared/metering"
)

// A billing-exempt account (account_limits.billing_exempt) passes the login
// check at $0 and its usage is recorded but not debited; before the platform
// migration that adds the column, logins and charges work as before.
func TestBillingExemptAccounts(t *testing.T) {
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
	schema := "exempt_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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
	if _, err = pool.Exec(ctx, `
		CREATE TABLE profiles(id uuid PRIMARY KEY, balance_usd numeric NOT NULL DEFAULT 0);
		CREATE TABLE api_keys(id uuid PRIMARY KEY, key_hash text NOT NULL, user_id uuid NOT NULL,
			is_active boolean NOT NULL DEFAULT true, expires_at timestamptz);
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
		INSERT INTO pricing_rates VALUES ('payg', 1, '1970-01-01', 0.00002, 0, 0);`); err != nil {
		t.Fatal(err)
	}

	owner, other := uuid.NewString(), uuid.NewString()
	ownerBox, otherBox := uuid.NewString(), uuid.NewString()
	if _, err = pool.Exec(ctx, `INSERT INTO profiles VALUES ($1, 0), ($2, 10)`, owner, other); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO api_keys(id, key_hash, user_id) VALUES ($1, 'owner-hash', $2)`, uuid.NewString(), owner); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO sandboxes VALUES ($1, $2, 'w1', 'payg', 1, 256), ($3, $4, 'w1', 'payg', 1, 256)`,
		ownerBox, owner, otherBox, other); err != nil {
		t.Fatal(err)
	}
	exemptFlags := func(t *testing.T) (bool, bool) {
		t.Helper()
		record, err := client.ResolveKey("owner-hash")
		if err != nil {
			t.Fatal(err)
		}
		profile, err := client.GetProfile(owner)
		if err != nil {
			t.Fatal(err)
		}
		return record.BillingExempt, profile.BillingExempt
	}
	balance := func(t *testing.T, id string) float64 {
		t.Helper()
		var v float64
		if err := pool.QueryRow(ctx, `SELECT balance_usd::float8 FROM profiles WHERE id = $1`, id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	minute := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	report := func(t *testing.T, m int) {
		t.Helper()
		bucket := minute.Add(time.Duration(m) * time.Minute).Format(time.RFC3339)
		if err := client.AccrueUsageMeters(ctx, []metering.Sample{
			{SandboxID: ownerBox, WorkerID: "w1", Bucket: bucket, VCPUSeconds: 30},
			{SandboxID: otherBox, WorkerID: "w1", Bucket: bucket, VCPUSeconds: 30},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Before the migration: no account_limits table, nobody is exempt.
	if key, profile := exemptFlags(t); key || profile {
		t.Fatalf("exempt before the migration: key %v, profile %v", key, profile)
	}
	report(t, 0)

	// Migration 0033: account_limits without billing_exempt. Unlimited is read.
	if _, err = pool.Exec(ctx, `
		CREATE TABLE account_limits(user_id uuid PRIMARY KEY, unlimited_running boolean NOT NULL DEFAULT false,
			max_running_sandboxes integer, note text NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO account_limits(user_id, unlimited_running) VALUES ($1, true)`, owner); err != nil {
		t.Fatal(err)
	}
	if record, err := client.ResolveKey("owner-hash"); err != nil || !record.Unlimited || record.BillingExempt {
		t.Fatalf("after 0033: %+v, %v; want unlimited, not exempt", record, err)
	}
	if profile, err := client.GetProfile(owner); err != nil || !profile.Unlimited || profile.BillingExempt {
		t.Fatalf("after 0033: %+v, %v; want unlimited, not exempt", profile, err)
	}
	// Migration 0034 adds billing_exempt.
	if _, err = pool.Exec(ctx, `ALTER TABLE account_limits ADD COLUMN billing_exempt boolean NOT NULL DEFAULT false`); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE account_limits SET billing_exempt = true WHERE user_id = $1`, owner); err != nil {
		t.Fatal(err)
	}
	if key, profile := exemptFlags(t); !key || !profile {
		t.Fatalf("not exempt after the migration: key %v, profile %v", key, profile)
	}

	if _, err = pool.Exec(ctx, `UPDATE profiles SET balance_usd = 5 WHERE id = $1`, owner); err != nil {
		t.Fatal(err)
	}
	report(t, 1)
	if got := balance(t, owner); got != 5 {
		t.Fatalf("exempt balance = %v, want 5 (not debited)", got)
	}
	if got, want := balance(t, other), 10-2*30*0.00002; math.Abs(got-want) > 1e-12 {
		t.Fatalf("other balance = %v, want %v (debited for both minutes)", got, want)
	}
	var recorded float64
	if err := pool.QueryRow(ctx, `SELECT coalesce(runtime_cost_usd, 0) FROM usage_meters WHERE sandbox_id = $1 AND bucket = $2`,
		ownerBox, minute.Add(time.Minute)).Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	if math.Abs(recorded-30*0.00002) > 1e-12 {
		t.Fatalf("exempt usage cost recorded = %v, want %v", recorded, 30*0.00002)
	}
}
