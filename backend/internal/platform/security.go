package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"
)

// SecurityEvent is one row of security_events (the admin page's Security
// panel). Subject never holds a full key: at most its prefix.
type SecurityEvent struct {
	Kind      string
	Severity  string // info, warn or high
	UserID    string
	APIKeyID  string
	IP        string
	UserAgent string
	Subject   string
	Detail    map[string]any
}

// InsertSecurityEvent records e with source control-plane.
func (c *Client) InsertSecurityEvent(ctx context.Context, e SecurityEvent) error {
	detail, err := json.Marshal(e.Detail)
	if err != nil || e.Detail == nil {
		detail = []byte("{}")
	}
	severity := e.Severity
	if severity == "" {
		severity = "info"
	}
	_, err = c.pool.Exec(ctx, `
		INSERT INTO security_events (kind, severity, source, user_id, api_key_id, ip, user_agent, subject, detail)
		VALUES ($1, $2, 'control-plane', NULLIF($3, '')::uuid, NULLIF($4, '')::uuid, NULLIF($5, ''), NULLIF($6, ''), NULLIF($7, ''), $8::jsonb)`,
		e.Kind, severity, e.UserID, e.APIKeyID, e.IP, e.UserAgent, e.Subject, string(detail))
	if err != nil {
		return fmt.Errorf("insert security event: %w", err)
	}
	return nil
}

// TouchAPIKeyIP notes that a key was used from ip. fresh is true the first
// time that key is seen from that address; addresses is how many the key
// has been seen from (counted only when fresh).
func (c *Client) TouchAPIKeyIP(ctx context.Context, apiKeyID, ip string) (fresh bool, addresses int, err error) {
	err = c.pool.QueryRow(ctx, `
		INSERT INTO api_key_ips (api_key_id, ip, requests) VALUES ($1::uuid, $2, 1)
		ON CONFLICT (api_key_id, ip) DO UPDATE
			SET last_seen_at = now(), requests = api_key_ips.requests + 1
		RETURNING (xmax = 0)`, apiKeyID, ip).Scan(&fresh)
	if err != nil {
		return false, 0, fmt.Errorf("touch api key ip: %w", err)
	}
	if !fresh {
		return false, 0, nil
	}
	if err := c.pool.QueryRow(ctx, `SELECT count(*) FROM api_key_ips WHERE api_key_id = $1::uuid`, apiKeyID).Scan(&addresses); err != nil {
		return true, 0, fmt.Errorf("count api key ips: %w", err)
	}
	return true, addresses, nil
}

// observabilityRetention is how long the admin page's tables keep rows. Each
// statement deletes one batch; RunObservabilityRetention repeats it until a
// batch comes back short.
var observabilityRetention = []struct {
	table string
	sql   string
}{
	{"security_events", `DELETE FROM security_events WHERE id IN
		(SELECT id FROM security_events WHERE created_at < now() - interval '90 days' LIMIT 5000)`},
	{"metric_counters", `DELETE FROM metric_counters WHERE ctid IN
		(SELECT ctid FROM metric_counters WHERE bucket < now() - interval '30 days' LIMIT 5000)`},
	{"api_key_ips", `DELETE FROM api_key_ips WHERE ctid IN
		(SELECT ctid FROM api_key_ips WHERE last_seen_at < now() - interval '90 days' LIMIT 5000)`},
}

const observabilityBatch = 5000

// pruneBatches runs one retention statement until a batch deletes fewer than
// observabilityBatch rows (or 20 batches), and returns how many went.
func pruneBatches(ctx context.Context, exec func(context.Context, string) (int64, error), sql string) (int64, error) {
	var total int64
	for i := 0; i < 20; i++ {
		n, err := exec(ctx, sql)
		total += n
		if err != nil {
			return total, err
		}
		if n < observabilityBatch {
			break
		}
	}
	return total, nil
}

// PruneObservability deletes expired security_events (90 days),
// metric_counters (30 days) and api_key_ips unseen for 90 days.
func (c *Client) PruneObservability(ctx context.Context) {
	exec := func(ctx context.Context, sql string) (int64, error) {
		tag, err := c.pool.Exec(ctx, sql)
		return tag.RowsAffected(), err
	}
	for _, rule := range observabilityRetention {
		runCtx, cancel := context.WithTimeout(ctx, time.Minute)
		n, err := pruneBatches(runCtx, exec, rule.sql)
		cancel()
		if err != nil {
			slog.Warn("observability retention failed", "table", rule.table, "deleted", n, "err", err)
			continue
		}
		if n > 0 {
			slog.Info("observability retention", "table", rule.table, "deleted", n)
		}
	}
}

// RunObservabilityRetention prunes once at start and then every hour.
func (c *Client) RunObservabilityRetention(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		c.PruneObservability(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
