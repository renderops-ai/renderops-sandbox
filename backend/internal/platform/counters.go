package platform

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Counters adds up per-minute counts in memory (model relay requests by user
// and status) and writes them to metric_counters once a minute, for the
// admin page. One row per minute, name and key, however many requests.
type Counters struct {
	client *Client
	now    func() time.Time

	mu   sync.Mutex
	rows map[CounterKey]*CounterRow
}

// CounterKey is one metric_counters row.
type CounterKey struct {
	Bucket time.Time // the minute
	Name   string
	Key    string
}

// CounterRow is what a minute added up to.
type CounterRow struct {
	Count int64
	SumMs int64
	MaxMs int64
}

// NewCounters makes a Counters writing through c (nil c: counts are kept
// and dropped on Flush, as in tests).
func NewCounters(c *Client) *Counters {
	return &Counters{client: c, now: time.Now, rows: map[CounterKey]*CounterRow{}}
}

// Add counts one event of name/key that took d.
func (c *Counters) Add(name, key string, d time.Duration) {
	ms := d.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	k := CounterKey{Bucket: c.now().UTC().Truncate(time.Minute), Name: name, Key: key}
	c.mu.Lock()
	defer c.mu.Unlock()
	row := c.rows[k]
	if row == nil {
		row = &CounterRow{}
		c.rows[k] = row
	}
	row.Count++
	row.SumMs += ms
	if ms > row.MaxMs {
		row.MaxMs = ms
	}
}

// drain takes everything counted so far.
func (c *Counters) drain() map[CounterKey]*CounterRow {
	c.mu.Lock()
	defer c.mu.Unlock()
	rows := c.rows
	c.rows = map[CounterKey]*CounterRow{}
	return rows
}

// Flush writes what was counted (adding to rows already there). A failed
// write is logged and its counts dropped: these are monitoring numbers.
func (c *Counters) Flush(ctx context.Context) {
	rows := c.drain()
	if c.client == nil || len(rows) == 0 {
		return
	}
	for k, v := range rows {
		if _, err := c.client.pool.Exec(ctx, `
			INSERT INTO metric_counters (bucket, name, key, count, sum_ms, max_ms)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (bucket, name, key) DO UPDATE SET
				count = metric_counters.count + EXCLUDED.count,
				sum_ms = metric_counters.sum_ms + EXCLUDED.sum_ms,
				max_ms = greatest(metric_counters.max_ms, EXCLUDED.max_ms)`,
			k.Bucket, k.Name, k.Key, v.Count, v.SumMs, v.MaxMs); err != nil {
			slog.Warn("metric counters write failed", "name", k.Name, "err", err)
			return
		}
	}
}

// Run flushes once a minute until ctx ends, then once more.
func (c *Counters) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			c.Flush(flushCtx)
			cancel()
			return
		case <-ticker.C:
			flushCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			c.Flush(flushCtx)
			cancel()
		}
	}
}
