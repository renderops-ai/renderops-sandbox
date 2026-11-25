package controlplane

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/renderops-ai/renderops-sandbox/db/platform"
	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// At a $0 balance an account can't start or resume sandboxes, and the credit
// sweep pauses the ones it has running, so nothing runs past what was paid
// for. Data is kept: after a top-up they resume as usual. Listing, deleting
// and pausing never need credit.

// creditReader is the part of the platform database the credit check needs.
type creditReader interface {
	HasCredit(ctx context.Context, userID string) (bool, error)
}

// requireCredit refuses to start or resume a sandbox for an owner without
// credit (a $0 balance and not billing-exempt).
func requireCredit(ctx context.Context, db creditReader, userID string) error {
	ok, err := db.HasCredit(ctx, userID)
	if err != nil {
		return fmt.Errorf("check balance: %w", err)
	}
	if !ok {
		return plane.ErrInsufficientBalance
	}
	return nil
}

// sandboxOwners is the part of the platform database that finds a sandbox's owner.
type sandboxOwners interface {
	GetSandbox(ctx context.Context, id string) (platform.SandboxRef, bool, error)
}

type ownerCreditReader interface {
	sandboxOwners
	creditReader
}

// requireSandboxCredit is requireCredit for the owner of sandboxID. A sandbox
// that isn't found is left to the resume itself to report.
func requireSandboxCredit(ctx context.Context, db ownerCreditReader, sandboxID string) error {
	ref, found, err := db.GetSandbox(ctx, sandboxID)
	if err != nil {
		return fmt.Errorf("read sandbox owner: %w", err)
	}
	if !found {
		return nil
	}
	return requireCredit(ctx, db, ref.UserID)
}

// creditResumer resumes a sandbox only when its owner has credit; the
// placement lookups pass through.
type creditResumer struct {
	placementResumer
	db ownerCreditReader
}

func (r creditResumer) Resume(ctx context.Context, sandboxID string) error {
	if err := requireSandboxCredit(ctx, r.db, sandboxID); err != nil {
		return err
	}
	return r.placementResumer.Resume(ctx, sandboxID)
}

// creditProvisioner provisions a sandbox only when its owner has credit.
type creditProvisioner struct {
	provisioner
	db creditReader
}

func (p creditProvisioner) Provision(ctx context.Context, request orchestrator.ProvisionRequest) (orchestrator.Placement, error) {
	if err := requireCredit(ctx, p.db, request.UserID); err != nil {
		return orchestrator.Placement{}, err
	}
	return p.provisioner.Provision(ctx, request)
}

// unpaidLister is the part of the platform database the credit sweep reads.
type unpaidLister interface {
	RunningSandboxesWithoutCredit(ctx context.Context, limit int) ([]platform.UnpaidSandbox, error)
}

type sandboxPauser interface {
	Pause(ctx context.Context, sandboxID string) error
}

const (
	creditSweepBatch       = 500
	creditSweepConcurrency = 8
	creditSweepPauseWait   = 2 * time.Minute
)

// RunCreditSweep pauses, every interval, the running sandboxes of accounts
// without credit, until ctx ends. A sandbox it couldn't pause is tried again
// on the next pass.
func (s *Service) RunCreditSweep(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweepUnpaid(ctx, s.db, s.orchestrator)
		}
	}
}

// sweepUnpaid pauses one batch of running sandboxes whose owners have no
// credit, a few at a time, and reports how many it paused and how many failed.
func sweepUnpaid(ctx context.Context, rows unpaidLister, pauser sandboxPauser) (paused, failed int) {
	unpaid, err := rows.RunningSandboxesWithoutCredit(ctx, creditSweepBatch)
	if err != nil {
		slog.Warn("credit sweep: listing sandboxes without credit failed", "component", "credit_sweep", "err", err)
		return 0, 0
	}
	if len(unpaid) == 0 {
		return 0, 0
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, creditSweepConcurrency)
	for _, sb := range unpaid {
		slots <- struct{}{}
		wg.Add(1)
		go func(sb platform.UnpaidSandbox) {
			defer wg.Done()
			defer func() { <-slots }()
			pauseCtx, cancel := context.WithTimeout(ctx, creditSweepPauseWait)
			defer cancel()
			err := pauser.Pause(pauseCtx, sb.ID)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed++
				slog.Warn("credit sweep: pause failed; retrying next pass",
					"component", "credit_sweep", "sandbox_id", sb.ID, "user_id", sb.UserID, "err", err)
				return
			}
			paused++
			slog.Info("credit sweep: paused a sandbox of an account without credit",
				"component", "credit_sweep", "sandbox_id", sb.ID, "user_id", sb.UserID)
		}(sb)
	}
	wg.Wait()
	slog.Info("credit sweep finished", "component", "credit_sweep", "paused", paused, "failed", failed)
	return paused, failed
}
