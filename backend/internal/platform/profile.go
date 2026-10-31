package platform

import (
	"context"
	"fmt"
)

type Profile struct {
	BalanceUSD float64
}

func (c *Client) GetProfile(userID string) (Profile, error) {
	var profile Profile
	err := c.pool.QueryRow(context.Background(), `
		SELECT balance_usd::double precision
		FROM profiles WHERE id = $1`, userID).Scan(&profile.BalanceUSD)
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
