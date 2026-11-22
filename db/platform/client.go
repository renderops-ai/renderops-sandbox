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
}

func (c *Client) ResolveKey(keyHash string) (KeyRecord, error) {
	record, err := c.resolveKey(keyHash, `
		SELECT k.id::text, k.user_id::text, k.is_active,
		       k.expires_at, p.balance_usd::double precision,
		       coalesce(a.billing_exempt, false)
		FROM api_keys k
		JOIN profiles p ON p.id = k.user_id
		LEFT JOIN account_limits a ON a.user_id = k.user_id
		WHERE k.key_hash = $1
		LIMIT 1`)
	if isUndefinedTableOrColumn(err) {
		// Before the platform migration adding account_limits.billing_exempt.
		record, err = c.resolveKey(keyHash, `
			SELECT k.id::text, k.user_id::text, k.is_active,
			       k.expires_at, p.balance_usd::double precision, false
			FROM api_keys k
			JOIN profiles p ON p.id = k.user_id
			WHERE k.key_hash = $1
			LIMIT 1`)
	}
	return record, err
}

func (c *Client) resolveKey(keyHash, query string) (KeyRecord, error) {
	var record KeyRecord
	var expiresAt *time.Time
	err := c.pool.QueryRow(context.Background(), query, keyHash).Scan(
		&record.ID, &record.UserID, &record.IsActive,
		&expiresAt, &record.BalanceUSD, &record.BillingExempt,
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
