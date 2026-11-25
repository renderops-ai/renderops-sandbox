package platform

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Client stores all platform state directly in PostgreSQL. Both the Go API and
// SvelteKit therefore use the same database and the same Better Auth sessions.
type Client struct {
	pool *pgxpool.Pool
}

// defaultMaxConns sizes each service's pool. pgxpool's own default,
// max(4, CPUs), gave the control plane and orchestrator 4 connections: under
// load, requests queued for one while RDS sat mostly idle (load test, Oct
// 2026). A pool_max_conns in the URL still wins.
const defaultMaxConns = 32

func NewClient(ctx context.Context, databaseURL string) (*Client, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse postgres url: %w", err)
	}
	if !strings.Contains(databaseURL, "pool_max_conns") {
		config.MaxConns = defaultMaxConns
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("create postgres pool: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect postgres: %w", err)
	}
	return &Client{pool: pool}, nil
}

func (c *Client) Close() { c.pool.Close() }

// KeyRecord is the resolved result of an api_keys lookup.
type KeyRecord struct {
	ID         string
	UserID     string
	IsActive   bool
	ExpiresAt  *string
	BalanceUSD float64
	// BillingExempt is an admin's exception (account_limits.billing_exempt):
	// a $0 balance doesn't block the account and its usage isn't debited.
	BillingExempt bool
	// Unlimited is an admin's exception (account_limits.unlimited_running): no
	// limit on running sandboxes and no API rate limit (the owner's account).
	Unlimited bool
}

func (c *Client) ResolveKey(keyHash string) (KeyRecord, error) {
	const keyColumns = `k.id::text, k.user_id::text, k.is_active, k.expires_at, p.balance_usd::double precision`
	var record KeyRecord
	err := firstWithSchema(
		// Platform migrations 0033 (account_limits) and 0034 (billing_exempt).
		func() error {
			var err error
			record, err = c.resolveKey(keyHash, `SELECT `+keyColumns+`,
				coalesce(a.billing_exempt, false), coalesce(a.unlimited_running, false)
				FROM api_keys k JOIN profiles p ON p.id = k.user_id
				LEFT JOIN account_limits a ON a.user_id = k.user_id
				WHERE k.key_hash = $1 LIMIT 1`)
			return err
		},
		// 0033 only.
		func() error {
			var err error
			record, err = c.resolveKey(keyHash, `SELECT `+keyColumns+`,
				false, coalesce(a.unlimited_running, false)
				FROM api_keys k JOIN profiles p ON p.id = k.user_id
				LEFT JOIN account_limits a ON a.user_id = k.user_id
				WHERE k.key_hash = $1 LIMIT 1`)
			return err
		},
		// Neither.
		func() error {
			var err error
			record, err = c.resolveKey(keyHash, `SELECT `+keyColumns+`, false, false
				FROM api_keys k JOIN profiles p ON p.id = k.user_id
				WHERE k.key_hash = $1 LIMIT 1`)
			return err
		},
	)
	return record, err
}

// firstWithSchema runs the queries from the newest schema to the oldest and
// stops at the first that doesn't fail on a table or column a later platform
// migration adds.
func firstWithSchema(queries ...func() error) error {
	var err error
	for _, query := range queries {
		if err = query(); !isUndefinedTableOrColumn(err) {
			return err
		}
	}
	return err
}

func (c *Client) resolveKey(keyHash, query string) (KeyRecord, error) {
	var record KeyRecord
	var expiresAt *time.Time
	err := c.pool.QueryRow(context.Background(), query, keyHash).Scan(
		&record.ID, &record.UserID, &record.IsActive,
		&expiresAt, &record.BalanceUSD, &record.BillingExempt, &record.Unlimited,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return KeyRecord{}, fmt.Errorf("key not found")
	}
	if err != nil {
		return KeyRecord{}, fmt.Errorf("resolve api key: %w", err)
	}
	if expiresAt != nil {
		value := expiresAt.UTC().Format(time.RFC3339)
		record.ExpiresAt = &value
	}
	return record, nil
}
