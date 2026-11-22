package platform

import (
	"context"
	"fmt"
)

type Profile struct {
	BalanceUSD float64
	// BillingExempt: see KeyRecord.BillingExempt.
	BillingExempt bool
}

func (c *Client) GetProfile(userID string) (Profile, error) {
	profile, err := c.getProfile(userID, `
		SELECT p.balance_usd::double precision, coalesce(a.billing_exempt, false)
		FROM profiles p
		LEFT JOIN account_limits a ON a.user_id = p.id
		WHERE p.id = $1`)
	if isUndefinedTableOrColumn(err) {
		// Before the platform migration adding account_limits.billing_exempt.
		profile, err = c.getProfile(userID, `
			SELECT balance_usd::double precision, false
			FROM profiles WHERE id = $1`)
	}
	return profile, err
}

func (c *Client) getProfile(userID, query string) (Profile, error) {
	var profile Profile
	err := c.pool.QueryRow(context.Background(), query, userID).Scan(&profile.BalanceUSD, &profile.BillingExempt)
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
