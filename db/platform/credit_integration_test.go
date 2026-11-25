package platform

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Credit is a balance above $0 or a billing exemption; the sweep's list holds
// only active sandboxes of accounts without credit, and before the platform
// migration adding billing_exempt it treats nobody as exempt.
func TestCreditAndUnpaidSandboxes(t *testing.T) {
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
	schema := "credit_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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
		CREATE TABLE sandboxes(id uuid PRIMARY KEY, user_id uuid NOT NULL, state text NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	paid, broke, exempt := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err = pool.Exec(ctx, `INSERT INTO profiles VALUES ($1, 5), ($2, 0), ($3, 0)`, paid, broke, exempt); err != nil {
		t.Fatal(err)
	}
	add := func(owner, state string) string {
		id := uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO sandboxes VALUES ($1, $2, $3)`, id, owner, state); err != nil {
			t.Fatal(err)
		}
		return id
	}
	add(paid, "active")
	brokeActive := add(broke, "active")
	add(broke, "paused")
	add(broke, "destroyed")
	exemptActive := add(exempt, "active")
	unpaidIDs := func() []string {
		t.Helper()
		unpaid, err := client.RunningSandboxesWithoutCredit(ctx, 100)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, len(unpaid))
		for _, u := range unpaid {
			ids = append(ids, u.ID)
		}
		slices.Sort(ids)
		return ids
	}
	sorted := func(ids ...string) []string { slices.Sort(ids); return ids }

	// Before the migration nobody is exempt.
	if got, want := unpaidIDs(), sorted(brokeActive, exemptActive); !slices.Equal(got, want) {
		t.Fatalf("unpaid before the migration = %v, want %v", got, want)
	}
	if _, err = pool.Exec(ctx, `
		CREATE TABLE account_limits(user_id uuid PRIMARY KEY, unlimited_running boolean NOT NULL DEFAULT false,
			max_running_sandboxes integer, billing_exempt boolean NOT NULL DEFAULT false, note text NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO account_limits(user_id, billing_exempt) VALUES ($1, true)`, exempt); err != nil {
		t.Fatal(err)
	}
	if got, want := unpaidIDs(), []string{brokeActive}; !slices.Equal(got, want) {
		t.Fatalf("unpaid after the migration = %v, want %v", got, want)
	}
	for user, want := range map[string]bool{paid: true, broke: false, exempt: true} {
		got, err := client.HasCredit(ctx, user)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("HasCredit(%s) = %v, want %v", user, got, want)
		}
	}
}
