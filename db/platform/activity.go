package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

// Hourly sandbox activity (sandbox_activity_hourly, platform migration 0030).
// The sandboxes page used to replay every lifecycle event of the window on
// each load: 436k events for an account that ran 218k sandboxes in a day.
// RunActivityRollup reads the audit events once, in slices, and adds each
// slice's counts to its account's hourly rows; the page reads those rows.
const (
	// activityBuckets log buckets of seconds, 12 a decade from 1 ms: bucket i
	// holds [1 ms × 10^(i/12), 1 ms × 10^((i+1)/12)), so a percentile read
	// from them is within about 10%. The dashboard reads them with the same
	// constants ($lib/activity-histogram.js).
	activityBuckets = 108
	// activityLag keeps a slice clear of events still being written: an
	// event's created_at is its transaction's start, before it commits. A
	// slice also stops at the oldest open transaction (activityOpenWindow).
	activityLag = 30 * time.Second
	// activityOpenWindow: transactions open longer than this don't hold the
	// rollup back (a session stuck in a transaction would freeze it); events
	// they write that far back aren't counted.
	activityOpenWindow = 10 * time.Minute
	// activitySlice is the most a slice reads; one that fails (an hour of a
	// load test is millions of events) is retried halved, down to
	// activityMinSlice, and grows back as slices succeed.
	activitySlice    = 10 * time.Minute
	activityMinSlice = time.Minute
	// activityBackfill is where a new rollup starts: the page's longest range.
	activityBackfill = 7 * 24 * time.Hour
	// activityRetention outlives the 7-day range by a day.
	activityRetention = 8 * 24 * time.Hour
	activityInterval  = 30 * time.Second
)

// activityBucketSQL is the histogram bucket of a value in seconds.
const activityBucketSQL = `least(107, greatest(0, floor(12 * log(greatest(%s, 0.001) / 0.001))))::int`

// RunActivityRollup keeps the hourly activity rows current until ctx ends:
// every activityInterval it reads the audit events up to activityLag ago, a
// slice at a time, and drops rows past activityRetention.
func (c *Client) RunActivityRollup(ctx context.Context) {
	ticker := time.NewTicker(activityInterval)
	defer ticker.Stop()
	slice := activitySlice
	for {
		for {
			caughtUp, err := c.rollActivitySlice(ctx, time.Now(), slice)
			if err != nil {
				// Smaller next time (and only after the next tick): a slice
				// that times out would otherwise fail the same way forever.
				slice = max(slice/2, activityMinSlice)
				slog.Warn("activity rollup failed", "slice", slice.String(), "err", err)
				break
			}
			slice = min(slice*2, activitySlice)
			if caughtUp {
				break
			}
			// A backfill: give the database a breath between hours.
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
		if err := c.pruneActivity(ctx, time.Now()); err != nil {
			slog.Warn("activity retention failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// activityHour is one account's increments for one hour from a slice.
type activityHour struct {
	UserID             string    `json:"user_id"`
	Hour               time.Time `json:"hour"`
	Created            int       `json:"created"`
	ExitsDeleted       int       `json:"exits_deleted"`
	ExitsMaxLifetime   int       `json:"exits_max_lifetime"`
	ExitsPausedExpired int       `json:"exits_paused_expired"`
	ExitsUnknown       int       `json:"exits_unknown"`
	LifetimeHist       []int     `json:"lifetime_hist"`
	StartupHist        []int     `json:"startup_hist"`
}

// activityCensus is how many of an account's sandboxes were alive at an hour's start.
type activityCensus struct {
	UserID   string    `json:"user_id"`
	Hour     time.Time `json:"hour"`
	Running  int       `json:"running"`
	Sleeping int       `json:"sleeping"`
}

// rollActivitySlice adds the audit events of one slice [from, to) to the
// hourly rows, and takes the census of any hour starting in it. The counts and
// the new processed_until commit together, so no event counts twice; the row
// lock lets one control plane roll at a time (another skips). caughtUp is
// true when there was nothing left to read.
func (c *Client) rollActivitySlice(ctx context.Context, now time.Time, slice time.Duration) (caughtUp bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin activity slice: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err = tx.Exec(ctx, `
		INSERT INTO sandbox_activity_rollup (id, processed_until) VALUES (1, $1)
		ON CONFLICT (id) DO NOTHING`, now.Add(-activityBackfill).UTC().Truncate(time.Hour)); err != nil {
		return false, fmt.Errorf("start activity rollup: %w", err)
	}
	var from time.Time
	err = tx.QueryRow(ctx, `SELECT processed_until FROM sandbox_activity_rollup WHERE id = 1 FOR UPDATE SKIP LOCKED`).Scan(&from)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil // another control plane is rolling
	}
	if err != nil {
		return false, fmt.Errorf("read activity rollup position: %w", err)
	}
	from = from.UTC()
	// Microseconds, as Postgres keeps processed_until: with the clock's
	// nanoseconds a caught-up slice would end a fraction after where it
	// starts, store the same point and never be done.
	to := now.Add(-activityLag).UTC().Truncate(time.Microsecond)
	if limit := from.Add(slice); to.After(limit) {
		to = limit
	}
	// Not past a transaction still open: what it writes is dated its start.
	var oldestOpen *time.Time
	if err = tx.QueryRow(ctx, `
		SELECT min(xact_start) FROM pg_stat_activity
		WHERE datname = current_database() AND pid <> pg_backend_pid()
			AND xact_start > now() - $1::interval`, activityOpenWindow.String()).Scan(&oldestOpen); err != nil {
		return false, fmt.Errorf("find open transactions: %w", err)
	}
	if oldestOpen != nil && oldestOpen.Before(to) {
		to = oldestOpen.UTC()
	}
	if !to.After(from) {
		return true, nil
	}

	hours := map[[2]string]*activityHour{}
	hourOf := func(userID string, hour time.Time) *activityHour {
		key := [2]string{userID, hour.UTC().Format(time.RFC3339)}
		h := hours[key]
		if h == nil {
			h = &activityHour{UserID: userID, Hour: hour.UTC(),
				LifetimeHist: make([]int, activityBuckets), StartupHist: make([]int, activityBuckets)}
			hours[key] = h
		}
		return h
	}

	// Creations: every sandbox row, however it was created (the API and agent
	// sessions). Only accounts that still exist: the rows reference profiles.
	rows, err := tx.Query(ctx, `
		SELECT s.user_id::text, date_trunc('hour', s.created_at, 'UTC'), count(*)::int
		FROM sandboxes s JOIN profiles p ON p.id = s.user_id
		WHERE s.created_at >= $1 AND s.created_at < $2
		GROUP BY 1, 2`, from, to)
	if err != nil {
		return false, fmt.Errorf("read sandbox creations: %w", err)
	}
	var userID string
	var hour time.Time
	var bucket, count int
	_, err = pgx.ForEachRow(rows, []any{&userID, &hour, &count}, func() error {
		hourOf(userID, hour).Created += count
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("read sandbox creations: %w", err)
	}

	// Startup times, which the API's create records on its audit event.
	rows, err = tx.Query(ctx, fmt.Sprintf(`
		SELECT e.scope_id::text, date_trunc('hour', e.created_at, 'UTC'), %s, count(*)::int
		FROM audit_events e JOIN profiles p ON p.id = e.scope_id
		WHERE e.action = 'sandbox.created' AND e.created_at >= $1 AND e.created_at < $2
			AND e.scope_type = 'personal' AND e.resource_type = 'sandbox' AND e.outcome = 'success'
			AND e.metadata->>'startup_duration_ms' ~ '^[0-9]{1,12}$'
		GROUP BY 1, 2, 3`, fmt.Sprintf(activityBucketSQL, `(e.metadata->>'startup_duration_ms')::float8 / 1000`)), from, to)
	if err != nil {
		return false, fmt.Errorf("read sandbox startup times: %w", err)
	}
	_, err = pgx.ForEachRow(rows, []any{&userID, &hour, &bucket, &count}, func() error {
		hourOf(userID, hour).StartupHist[bucket] += count
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("read sandbox startup times: %w", err)
	}

	// Exits: a sandbox's first exited (with its reason) or lost event, with
	// how long it had lived (bucket -1: its row is gone). Every way a sandbox
	// ends records sandbox.exited (recordSandboxExit) or sandbox.lost; the API
	// delete's sandbox.destroyed comes with an exited event, so it isn't read.
	rows, err = tx.Query(ctx, fmt.Sprintf(`
		SELECT e.scope_id::text, date_trunc('hour', e.created_at, 'UTC'),
			CASE WHEN e.action = 'sandbox.exited'
					AND e.metadata->>'exit_reason' IN ('deleted', 'max_lifetime', 'paused_expired')
				THEN e.metadata->>'exit_reason' ELSE 'unknown' END,
			CASE WHEN s.created_at IS NULL THEN -1 ELSE %s END,
			count(*)::int
		FROM audit_events e
			JOIN profiles p ON p.id = e.scope_id
			LEFT JOIN sandboxes s ON s.id = CASE
				WHEN e.resource_id ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
				THEN e.resource_id::uuid END
		WHERE e.action IN ('sandbox.exited', 'sandbox.lost') AND e.created_at >= $1 AND e.created_at < $2
			AND e.scope_type = 'personal' AND e.resource_type = 'sandbox'
			AND NOT EXISTS (
				SELECT 1 FROM audit_events f
				WHERE f.resource_type = 'sandbox' AND f.resource_id = e.resource_id
					AND f.action IN ('sandbox.exited', 'sandbox.lost')
					AND (f.created_at, f.id) < (e.created_at, e.id))
		GROUP BY 1, 2, 3, 4`, fmt.Sprintf(activityBucketSQL, `extract(epoch from e.created_at - s.created_at)`)), from, to)
	if err != nil {
		return false, fmt.Errorf("read sandbox exits: %w", err)
	}
	var reason string
	_, err = pgx.ForEachRow(rows, []any{&userID, &hour, &reason, &bucket, &count}, func() error {
		h := hourOf(userID, hour)
		switch reason {
		case "deleted":
			h.ExitsDeleted += count
		case "max_lifetime":
			h.ExitsMaxLifetime += count
		case "paused_expired":
			h.ExitsPausedExpired += count
		default:
			h.ExitsUnknown += count
		}
		if bucket >= 0 {
			h.LifetimeHist[bucket] += count
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("read sandbox exits: %w", err)
	}

	// The census of each hour starting in the slice: sandboxes created by
	// then and not stopped (live now, or changed since: a stopped sandbox's
	// last change is its stop), sleeping if paused since before it. Taken
	// just after the hour this is exact; a backfill rebuilds it from today's
	// rows, so there a sandbox paused then and since resumed or stopped
	// counts as running.
	var census []activityCensus
	for b := from.Truncate(time.Hour); b.Before(to); b = b.Add(time.Hour) {
		if b.Before(from) {
			continue
		}
		rows, err = tx.Query(ctx, `
			SELECT s.user_id::text,
				count(*) FILTER (WHERE NOT (s.state = 'paused' AND s.paused_at <= $1))::int,
				count(*) FILTER (WHERE s.state = 'paused' AND s.paused_at <= $1)::int
			FROM sandboxes s JOIN profiles p ON p.id = s.user_id
			WHERE s.created_at <= $1
				AND (s.state IN ('scheduling', 'provisioning', 'active', 'creating', 'resuming',
					'paused', 'pausing', 'destroying') OR s.updated_at > $1)
			GROUP BY 1`, b)
		if err != nil {
			return false, fmt.Errorf("count sandboxes alive at %s: %w", b.Format(time.RFC3339), err)
		}
		var running, sleeping int
		_, err = pgx.ForEachRow(rows, []any{&userID, &running, &sleeping}, func() error {
			census = append(census, activityCensus{UserID: userID, Hour: b, Running: running, Sleeping: sleeping})
			return nil
		})
		if err != nil {
			return false, fmt.Errorf("count sandboxes alive at %s: %w", b.Format(time.RFC3339), err)
		}
	}

	if len(hours) > 0 {
		increments := make([]*activityHour, 0, len(hours))
		for _, h := range hours {
			increments = append(increments, h)
		}
		body, err := json.Marshal(increments)
		if err != nil {
			return false, fmt.Errorf("encode activity increments: %w", err)
		}
		if _, err = tx.Exec(ctx, `
			INSERT INTO sandbox_activity_hourly AS h (
				user_id, hour, created, exits_deleted, exits_max_lifetime, exits_paused_expired,
				exits_unknown, lifetime_hist, startup_hist
			)
			SELECT user_id, hour, created, exits_deleted, exits_max_lifetime, exits_paused_expired,
				exits_unknown, lifetime_hist, startup_hist
			FROM jsonb_to_recordset($1::jsonb) AS r(
				user_id uuid, hour timestamptz, created int, exits_deleted int, exits_max_lifetime int,
				exits_paused_expired int, exits_unknown int, lifetime_hist int[], startup_hist int[]
			)
			ON CONFLICT (user_id, hour) DO UPDATE SET
				created = h.created + EXCLUDED.created,
				exits_deleted = h.exits_deleted + EXCLUDED.exits_deleted,
				exits_max_lifetime = h.exits_max_lifetime + EXCLUDED.exits_max_lifetime,
				exits_paused_expired = h.exits_paused_expired + EXCLUDED.exits_paused_expired,
				exits_unknown = h.exits_unknown + EXCLUDED.exits_unknown,
				lifetime_hist = ARRAY(SELECT a + b FROM unnest(h.lifetime_hist, EXCLUDED.lifetime_hist)
					WITH ORDINALITY AS t(a, b, i) ORDER BY i),
				startup_hist = ARRAY(SELECT a + b FROM unnest(h.startup_hist, EXCLUDED.startup_hist)
					WITH ORDINALITY AS t(a, b, i) ORDER BY i)`, body); err != nil {
			return false, fmt.Errorf("add activity increments: %w", err)
		}
	}
	if len(census) > 0 {
		body, err := json.Marshal(census)
		if err != nil {
			return false, fmt.Errorf("encode activity census: %w", err)
		}
		if _, err = tx.Exec(ctx, `
			INSERT INTO sandbox_activity_hourly (user_id, hour, running, sleeping)
			SELECT user_id, hour, running, sleeping
			FROM jsonb_to_recordset($1::jsonb) AS r(user_id uuid, hour timestamptz, running int, sleeping int)
			ON CONFLICT (user_id, hour) DO UPDATE SET running = EXCLUDED.running, sleeping = EXCLUDED.sleeping`,
			body); err != nil {
			return false, fmt.Errorf("store activity census: %w", err)
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE sandbox_activity_rollup SET processed_until = $1 WHERE id = 1`, to); err != nil {
		return false, fmt.Errorf("advance activity rollup: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit activity slice: %w", err)
	}
	return false, nil
}

// pruneActivity drops hourly rows past activityRetention.
func (c *Client) pruneActivity(ctx context.Context, now time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := c.pool.Exec(ctx, `DELETE FROM sandbox_activity_hourly WHERE hour < $1`, now.Add(-activityRetention)); err != nil {
		return fmt.Errorf("prune sandbox activity: %w", err)
	}
	return nil
}
