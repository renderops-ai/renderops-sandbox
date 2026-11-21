package platform

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
)

// countRunningSQL counts an owner's running sandboxes ($1), leaving out one
// sandbox ($2, the one being started; a nil UUID leaves out none). Running
// means holding a VM or about to: provisioning, active, resuming. Paused
// sandboxes run nothing, and a "scheduling" row hasn't reached a worker (a
// create that stopped there would otherwise hold a spot forever). It reads the
// sandboxes_user_state_idx index.
const countRunningSQL = `
	SELECT count(*) FROM sandboxes
	WHERE user_id=$1::uuid
	  AND state IN ('provisioning','active','resuming')
	  AND id <> $2::uuid`

// runningLimitLockSpace is the first key of the two-key advisory lock that
// makes one owner's sandbox starts take turns. Two-key advisory locks never
// conflict with the single-key ones used elsewhere.
const runningLimitLockSpace int32 = 1397771617

const noSandbox = "00000000-0000-0000-0000-000000000000"

// RunningLimit is an owner's limit on running sandboxes: an admin's exception
// for that account (the platform's account_limits table) when there is one,
// else the execution policy's max_sessions.
type RunningLimit struct {
	Max int
	// Unlimited accounts are neither counted nor locked when they start a
	// sandbox; the workers' capacity is their only bound.
	Unlimited bool
}

// RunningCount is an owner's running sandboxes and the limit on them.
type RunningCount struct {
	Running int
	Limit   RunningLimit
}

// RunningSandboxes returns how many sandboxes userID has running and its
// limit. It is the cheap check before a create writes its row; the
// transactions that start a sandbox enforce the limit themselves.
func (c *Client) RunningSandboxes(ctx context.Context, userID string) (RunningCount, error) {
	limit, err := runningLimit(ctx, c.pool, userID)
	if err != nil {
		return RunningCount{}, err
	}
	var running int
	if err := c.pool.QueryRow(ctx, countRunningSQL, userID, noSandbox).Scan(&running); err != nil {
		return RunningCount{}, fmt.Errorf("count running sandboxes: %w", err)
	}
	return RunningCount{Running: running, Limit: limit}, nil
}

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// runningLimit reads userID's limit. With no policy row nothing starts: the
// control plane can't start without one either. Before the platform migration
// that adds account_limits, the policy alone applies. The table's existence is
// asked first because, inside a transaction, querying a missing table would
// abort the transaction.
func runningLimit(ctx context.Context, db queryRower, userID string) (RunningLimit, error) {
	var policyMax int
	err := db.QueryRow(ctx, `SELECT max_sessions FROM execution_policies WHERE id='default'`).Scan(&policyMax)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunningLimit{}, errors.New("read running sandbox limit: execution policy 'default' is missing")
	}
	if err != nil {
		return RunningLimit{}, fmt.Errorf("read running sandbox limit: %w", err)
	}

	var haveExceptions bool
	if err := db.QueryRow(ctx, `SELECT to_regclass('account_limits') IS NOT NULL`).Scan(&haveExceptions); err != nil {
		return RunningLimit{}, fmt.Errorf("look for account limits: %w", err)
	}
	if !haveExceptions {
		return RunningLimit{Max: policyMax}, nil
	}

	var unlimited bool
	var accountMax *int
	err = db.QueryRow(ctx, `
		SELECT unlimited_running, max_running_sandboxes
		FROM account_limits
		WHERE user_id=$1::uuid`, userID).Scan(&unlimited, &accountMax)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunningLimit{Max: policyMax}, nil
	}
	if err != nil {
		return RunningLimit{}, fmt.Errorf("read account limits: %w", err)
	}
	switch {
	case unlimited:
		return RunningLimit{Unlimited: true}, nil
	case accountMax != nil:
		return RunningLimit{Max: *accountMax}, nil
	default:
		return RunningLimit{Max: policyMax}, nil
	}
}

// enforceRunningLimit refuses to start sandboxID when its owner already runs
// as many sandboxes as its limit allows. It runs in the transaction that
// moves the sandbox into a running state, after that transaction locked the
// sandbox's row. The owner's lock it takes holds until the transaction ends,
// so one owner's concurrent starts are counted one at a time and can't all
// pass on the same count. Unlimited owners skip the lock and the count.
func enforceRunningLimit(ctx context.Context, tx pgx.Tx, sandboxID string) error {
	var userID string
	if err := tx.QueryRow(ctx, `SELECT user_id::text FROM sandboxes WHERE id=$1::uuid`, sandboxID).Scan(&userID); err != nil {
		return fmt.Errorf("read sandbox owner: %w", err)
	}
	limit, err := runningLimit(ctx, tx, userID)
	if err != nil {
		return err
	}
	if limit.Unlimited {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`, runningLimitLockSpace, userID); err != nil {
		return fmt.Errorf("lock owner's running sandboxes: %w", err)
	}
	var running int
	if err := tx.QueryRow(ctx, countRunningSQL, userID, sandboxID).Scan(&running); err != nil {
		return fmt.Errorf("count running sandboxes: %w", err)
	}
	if running >= limit.Max {
		return fmt.Errorf("%w: %d running, the limit is %d", orchestrator.ErrSandboxLimit, running, limit.Max)
	}
	return nil
}
