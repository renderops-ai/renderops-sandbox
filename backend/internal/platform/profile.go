package platform

import (
	"backend/internal/billing"
	"context"
	"fmt"
	"log/slog"
	"time"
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

// legacyBilledSkew tolerates clock drift when accepting a legacy watermark.
const legacyBilledSkew = 5 * time.Minute

// billingStart returns where unbilled runtime begins: the latest of created_at,
// runtime_billed_until, and the legacy metadata.last_billed_at watermark written
// by the previous release (still read during the switch to the column). The
// legacy value lived in client-writable metadata, so it only counts when it
// parses and is not in the future; rejected reports a value that was ignored.
func billingStart(createdAt time.Time, billedUntil *time.Time, legacy *string, now time.Time) (start time.Time, rejected bool) {
	start = createdAt
	if billedUntil != nil && billedUntil.After(start) {
		start = *billedUntil
	}
	if legacy == nil || *legacy == "" {
		return start, false
	}
	legacyAt, err := time.Parse(time.RFC3339Nano, *legacy)
	if err != nil || legacyAt.After(now.Add(legacyBilledSkew)) {
		return start, true
	}
	if legacyAt.After(start) {
		start = legacyAt
	}
	return start, false
}

// BillSandboxRuntime charges unbilled wall-clock time for one sandbox at its
// size's rate (rates.RatePerSec: per vCPU and GiB, or flat), debits the
// owner's balance, and advances runtime_billed_until so the same seconds are
// never charged twice.
func (c *Client) BillSandboxRuntime(ctx context.Context, sandboxID string, rates billing.Config) {
	if sandboxID == "" || !rates.Charges() {
		return
	}
	key, ok := sandboxKey(sandboxID)
	if !ok {
		slog.Warn("bill runtime: malformed sandbox id", "sandbox_id", sandboxID)
		return
	}

	tx, err := c.pool.Begin(ctx)
	if err != nil {
		slog.Warn("bill runtime: begin failed", "err", err)
		return
	}
	defer tx.Rollback(ctx)

	var (
		userID       string
		state        string
		createdAt    time.Time
		updatedAt    time.Time
		lastUsedAt   *time.Time
		pausedAt     *time.Time
		billedUntil  *time.Time
		legacyBilled *string
		vcpus        int
		memoryMB     int
	)
	// The legacy watermark is read as raw text: casting it in SQL would fail the
	// whole query (and skip billing) on a malformed value.
	err = tx.QueryRow(ctx, `
		SELECT user_id::text,
		       COALESCE(vcpus, 0),
		       COALESCE(memory_mb, 0),
		       state,
		       created_at,
		       updated_at,
		       last_used_at,
		       paused_at,
		       runtime_billed_until,
		       CASE WHEN jsonb_typeof(metadata) = 'object' THEN metadata->>'last_billed_at' END
		FROM sandboxes
		WHERE id = $1::uuid
		FOR UPDATE`, key).Scan(
		&userID, &vcpus, &memoryMB, &state, &createdAt, &updatedAt, &lastUsedAt, &pausedAt, &billedUntil, &legacyBilled,
	)
	if err != nil {
		slog.Warn("bill runtime: load sandbox failed", "sandbox_id", sandboxID, "err", err)
		return
	}

	start, rejected := billingStart(createdAt, billedUntil, legacyBilled, time.Now())
	if rejected {
		slog.Warn("bill runtime: ignored invalid legacy watermark",
			"sandbox_id", sandboxID, "last_billed_at", *legacyBilled)
	}

	var end time.Time
	switch state {
	case "active", "creating", "resuming":
		end = time.Now().UTC()
	case "paused", "pausing":
		if pausedAt != nil {
			end = pausedAt.UTC()
		} else {
			end = updatedAt.UTC()
		}
	default:
		if lastUsedAt != nil {
			end = lastUsedAt.UTC()
		} else {
			end = updatedAt.UTC()
		}
	}

	seconds := end.Sub(start).Seconds()
	if seconds < 1 {
		return
	}
	cost := seconds * rates.RatePerSec(vcpus, memoryMB)
	if cost <= 0 {
		return
	}

	if _, err = tx.Exec(ctx, `
		UPDATE profiles
		SET balance_usd = GREATEST(0::numeric, balance_usd - $2::numeric)
		WHERE id = $1`, userID, cost); err != nil {
		slog.Warn("bill runtime: debit failed", "user_id", userID, "err", err)
		return
	}

	// Stamp the watermark so we never double-charge these seconds, and drop the
	// legacy metadata copy so only the server-owned column remains.
	if _, err = tx.Exec(ctx, `
		UPDATE sandboxes
		SET runtime_billed_until = $2,
		    metadata = CASE
		                 WHEN jsonb_typeof(metadata) = 'object' THEN metadata - 'last_billed_at'
		                 ELSE metadata
		               END
		WHERE id = $1::uuid`, key, end.UTC()); err != nil {
		slog.Warn("bill runtime: stamp runtime_billed_until failed", "sandbox_id", sandboxID, "err", err)
		return
	}

	if err = tx.Commit(ctx); err != nil {
		slog.Warn("bill runtime: commit failed", "err", err)
		return
	}
	slog.Info("billed sandbox runtime",
		"sandbox_id", sandboxID,
		"user_id", userID,
		"seconds", int(seconds),
		"cost_usd", cost,
	)
}
