package platform

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

type Profile struct {
	BalanceUSD float64
	// BillingExempt and Unlimited: see KeyRecord.
	BillingExempt bool
	Unlimited     bool
}

func (c *Client) GetProfile(userID string) (Profile, error) {
	var profile Profile
	err := firstWithSchema(
		func() error {
			var err error
			profile, err = c.getProfile(userID, `
				SELECT p.balance_usd::double precision, coalesce(a.billing_exempt, false), coalesce(a.unlimited_running, false)
				FROM profiles p LEFT JOIN account_limits a ON a.user_id = p.id
				WHERE p.id = $1`)
			return err
		},
		func() error {
			var err error
			profile, err = c.getProfile(userID, `
				SELECT p.balance_usd::double precision, false, coalesce(a.unlimited_running, false)
				FROM profiles p LEFT JOIN account_limits a ON a.user_id = p.id
				WHERE p.id = $1`)
			return err
		},
		func() error {
			var err error
			profile, err = c.getProfile(userID, `SELECT balance_usd::double precision, false, false FROM profiles WHERE id = $1`)
			return err
		},
	)
	return profile, err
}

func (c *Client) getProfile(userID, query string) (Profile, error) {
	var profile Profile
	err := c.pool.QueryRow(context.Background(), query, userID).Scan(&profile.BalanceUSD, &profile.BillingExempt, &profile.Unlimited)
	if err != nil {
		return Profile{}, fmt.Errorf("get profile: %w", err)
	}
	return profile, nil
}

// DebitBalance subtracts amount from the user's credit balance (never below zero).
func (c *Client) DebitBalance(ctx context.Context, userID string, amount float64) error {
	if amount <= 0 || userID == "" {
		return nil
	}
	tag, err := c.pool.Exec(ctx, `
		UPDATE profiles
		SET balance_usd = GREATEST(0::numeric, balance_usd - $2::numeric)
		WHERE id = $1`, userID, amount)
	if err != nil {
		return fmt.Errorf("debit balance: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("debit balance: profile %s not found", userID)
	}
	return nil
}

// HasCredit reports whether userID may start or resume sandboxes: a balance
// above $0, or a billing-exempt account.
func (c *Client) HasCredit(ctx context.Context, userID string) (bool, error) {
	profile, err := c.GetProfile(userID)
	if err != nil {
		return false, err
	}
	return profile.BalanceUSD > 0 || profile.BillingExempt, nil
}

// UnpaidSandbox is a running sandbox whose owner has no credit left.
type UnpaidSandbox struct {
	ID     string
	UserID string
}

// RunningSandboxesWithoutCredit returns up to limit running sandboxes whose
// owners have a $0 balance and aren't billing-exempt. Before the platform
// migration adding account_limits.billing_exempt, nobody is exempt.
func (c *Client) RunningSandboxesWithoutCredit(ctx context.Context, limit int) ([]UnpaidSandbox, error) {
	unpaid, err := c.runningWithoutCredit(ctx, limit, `
		SELECT s.id::text, s.user_id::text
		FROM profiles p
		JOIN sandboxes s ON s.user_id = p.id AND s.state = 'active'
		WHERE p.balance_usd <= 0
		  AND NOT EXISTS (SELECT 1 FROM account_limits a WHERE a.user_id = p.id AND a.billing_exempt)
		LIMIT $1`)
	if isUndefinedTableOrColumn(err) {
		unpaid, err = c.runningWithoutCredit(ctx, limit, `
			SELECT s.id::text, s.user_id::text
			FROM profiles p
			JOIN sandboxes s ON s.user_id = p.id AND s.state = 'active'
			WHERE p.balance_usd <= 0
			LIMIT $1`)
	}
	return unpaid, err
}

func (c *Client) runningWithoutCredit(ctx context.Context, limit int, query string) ([]UnpaidSandbox, error) {
	rows, err := c.pool.Query(ctx, query, limit)
	if err != nil {
		return nil, fmt.Errorf("list unpaid running sandboxes: %w", err)
	}
	unpaid, err := pgx.CollectRows(rows, pgx.RowToStructByPos[UnpaidSandbox])
	if err != nil {
		return nil, fmt.Errorf("list unpaid running sandboxes: %w", err)
	}
	return unpaid, nil
}
