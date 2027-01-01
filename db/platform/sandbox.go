package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/metering"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type Sandbox struct {
	ID            string `json:"id"`
	UserID        string `json:"user_id"`
	APIKeyID      string `json:"api_key_id,omitempty"`
	Image         string `json:"image"`
	Name          string `json:"name"`
	State         string `json:"state"`
	BillingModel  string `json:"billing_model"`
	VCPUs         int    `json:"vcpus"`
	MemoryMB      int    `json:"memory_mb"`
	DiskGB        int    `json:"disk_gb"`
	Internet      bool   `json:"internet"`
	IdleTimeoutMs int    `json:"idle_timeout_ms"`
	// MaxLifetimeMs is the longest the sandbox runs before it pauses,
	// counted from its start or last resume; 0 stores NULL (the policy's
	// default applies, see Adoption).
	MaxLifetimeMs int            `json:"max_lifetime_ms,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
	// PausedRetentionMs is how long the sandbox is kept once paused, then
	// deleted; 0 stores NULL (30 days applies, see pausedRetention).
	PausedRetentionMs int `json:"paused_retention_ms,omitempty"`
}

type SandboxListItem struct {
	ID            string         `json:"id"`
	Name          string         `json:"name"`
	State         string         `json:"state"`
	BillingModel  string         `json:"billing_model"`
	Image         string         `json:"image"`
	VCPUs         int            `json:"vcpus"`
	MemoryMB      int            `json:"memory_mb"`
	DiskGB        int            `json:"disk_gb"`
	IdleTimeoutMs int            `json:"idle_timeout_ms"`
	Metadata      map[string]any `json:"metadata,omitempty"`
	Created       string         `json:"created_at,omitempty"`
}

const upsertSandboxQuery = `INSERT INTO sandboxes (id,user_id,api_key_id,name,state,billing_model,image,vcpus,memory_mb,disk_gb,internet,idle_timeout_ms,expires_at,metadata,max_lifetime_ms,paused_retention_ms) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12::integer,now()+(($12::integer)*interval '1 millisecond'),$13,NULLIF($14::integer,0),NULLIF($15::integer,0)) ON CONFLICT (id) DO UPDATE SET user_id=EXCLUDED.user_id,api_key_id=EXCLUDED.api_key_id,name=EXCLUDED.name,state=EXCLUDED.state,billing_model=EXCLUDED.billing_model,image=EXCLUDED.image,vcpus=EXCLUDED.vcpus,memory_mb=EXCLUDED.memory_mb,disk_gb=EXCLUDED.disk_gb,internet=EXCLUDED.internet,idle_timeout_ms=EXCLUDED.idle_timeout_ms,expires_at=EXCLUDED.expires_at,metadata=EXCLUDED.metadata,max_lifetime_ms=EXCLUDED.max_lifetime_ms,paused_retention_ms=EXCLUDED.paused_retention_ms,updated_at=now()`

const insertSandboxQuery = `
		INSERT INTO sandboxes (
			id,user_id,api_key_id,name,state,billing_model,image,
			vcpus,memory_mb,disk_gb,internet,idle_timeout_ms,expires_at,metadata,max_lifetime_ms,
			paused_retention_ms
		)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12::integer,now()+(($12::integer)*interval '1 millisecond'),$13,NULLIF($14::integer,0),
			NULLIF($15::integer,0))`

// ListSandboxes lists the owner's sandboxes, newest first: every one but the
// destroyed, and a lost one only for a day after it was lost (MarkPlacementLost
// stamps updated_at), so lost sandboxes leave the list like destroyed ones.
// GET /session/{id} keeps answering 410 with the reason after that.
func (c *Client) ListSandboxes(ctx context.Context, userID string) ([]SandboxListItem, error) {
	rows, err := c.pool.Query(ctx, `SELECT id::text,name,state,billing_model,COALESCE(image,'alpine'),vcpus,memory_mb,disk_gb,idle_timeout_ms,COALESCE(metadata,'{}'::jsonb),created_at FROM sandboxes WHERE user_id=$1 AND state<>'destroyed' AND (state<>'lost' OR updated_at>=now()-interval '1 day') ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("list sandboxes: %w", err)
	}
	defer rows.Close()
	items := make([]SandboxListItem, 0)
	for rows.Next() {
		var item SandboxListItem
		var metadata []byte
		var created time.Time
		if err := rows.Scan(&item.ID, &item.Name, &item.State, &item.BillingModel, &item.Image, &item.VCPUs, &item.MemoryMB, &item.DiskGB, &item.IdleTimeoutMs, &metadata, &created); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(metadata, &item.Metadata)
		delete(item.Metadata, legacyBilledKey) // server-owned; not part of the caller's labels
		item.Created = created.UTC().Format(time.RFC3339)
		items = append(items, item)
	}
	return items, rows.Err()
}

func (c *Client) UpsertSandbox(ctx context.Context, sb Sandbox) {
	metadata, _ := marshalSandboxMetadata(sb.Metadata)
	var apiKeyID any
	if sb.APIKeyID != "" {
		apiKeyID = sb.APIKeyID
	}
	_, err := c.pool.Exec(ctx, upsertSandboxQuery, sb.ID, sb.UserID, apiKeyID, sb.Name, sb.State, sb.BillingModel, sb.Image, sb.VCPUs, sb.MemoryMB, sb.DiskGB, sb.Internet, sb.IdleTimeoutMs, metadata, sb.MaxLifetimeMs, sb.PausedRetentionMs)
	if err != nil {
		slog.Warn("sandbox upsert failed", "err", err)
	}
}

// UpdateSandboxDetails enriches the durable row created by the control plane.
// It deliberately does not update lifecycle or resource fields, which are owned
// by the control-plane/orchestrator provisioning transaction.
func (c *Client) UpdateSandboxDetails(ctx context.Context, sb Sandbox) error {
	key, ok := sandboxKey(sb.ID)
	if !ok {
		return fmt.Errorf("update sandbox details: sandbox %s not found", sb.ID)
	}
	metadata, err := marshalSandboxMetadata(sb.Metadata)
	if err != nil {
		return fmt.Errorf("marshal sandbox metadata: %w", err)
	}
	var apiKeyID any
	if sb.APIKeyID != "" {
		apiKeyID = sb.APIKeyID
	}
	tag, err := c.pool.Exec(ctx, `
		UPDATE sandboxes
		SET api_key_id=$2,
		    name=$3,
		    metadata=$4,
		    updated_at=now()
		WHERE id=$1::uuid`,
		key,
		apiKeyID,
		sb.Name,
		metadata,
	)
	if err != nil {
		return fmt.Errorf("update sandbox details: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("update sandbox details: sandbox %s not found", sb.ID)
	}
	return nil
}

// InsertSandbox creates the durable scheduling row before any worker capacity
// is reserved or VM boot is attempted.
func (c *Client) InsertSandbox(ctx context.Context, sb Sandbox) error {
	metadata, err := marshalSandboxMetadata(sb.Metadata)
	if err != nil {
		return fmt.Errorf("marshal sandbox metadata: %w", err)
	}
	var apiKeyID any
	if sb.APIKeyID != "" {
		apiKeyID = sb.APIKeyID
	}
	_, err = c.pool.Exec(ctx, insertSandboxQuery,
		sb.ID,
		sb.UserID,
		apiKeyID,
		sb.Name,
		sb.State,
		sb.BillingModel,
		sb.Image,
		sb.VCPUs,
		sb.MemoryMB,
		sb.DiskGB,
		sb.Internet,
		sb.IdleTimeoutMs,
		metadata,
		sb.MaxLifetimeMs,
		sb.PausedRetentionMs,
	)
	if err != nil {
		return fmt.Errorf("insert sandbox: %w", err)
	}
	return nil
}

// legacyBilledKey is the server-owned billing watermark that used to live in
// metadata. Billing no longer reads it (meters are charged as they're stored,
// AccrueUsageMeters), but it stays out of what callers can write.
const legacyBilledKey = "last_billed_at"

func marshalSandboxMetadata(metadata map[string]any) ([]byte, error) {
	if metadata == nil {
		return []byte("{}"), nil
	}
	clean := maps.Clone(metadata)
	delete(clean, legacyBilledKey)
	return json.Marshal(clean)
}

func (c *Client) UpdateSandboxState(ctx context.Context, id, state string) {
	var err error
	switch state {
	case "paused":
		// Capture pause time for billing/runtime; keep last_used_at as last activity.
		_, err = c.pool.Exec(ctx, `UPDATE sandboxes SET state=$2,updated_at=now(),paused_at=now(),expires_at=now()+interval '7 days' WHERE id=$1`, id, state)
	case "active":
		_, err = c.pool.Exec(ctx, `UPDATE sandboxes SET state=$2,updated_at=now(),last_used_at=now(),paused_at=NULL,expires_at=now()+(idle_timeout_ms*interval '1 millisecond') WHERE id=$1`, id, state)
	case "destroyed", "destroying", "error":
		// Stamp last_used_at so dashboard duration (created → end) is non-zero.
		_, err = c.pool.Exec(ctx, `UPDATE sandboxes SET state=$2,updated_at=now(),last_used_at=now(),expires_at=NULL WHERE id=$1`, id, state)
	default:
		_, err = c.pool.Exec(ctx, `UPDATE sandboxes SET state=$2,updated_at=now() WHERE id=$1`, id, state)
	}
	if err != nil {
		slog.Warn("sandbox state update failed", "err", err)
	}
}

// TouchSandbox advances the durable activity projection after a successful execution.
func (c *Client) TouchSandbox(ctx context.Context, id string) {
	_, err := c.pool.Exec(ctx, `UPDATE sandboxes SET last_used_at=now(),expires_at=now()+(idle_timeout_ms*interval '1 millisecond'),updated_at=now() WHERE id=$1`, id)
	if err != nil {
		slog.Warn("sandbox activity update failed", "sandbox_id", id, "err", err)
	}
}

type SandboxRun struct {
	ID         string `json:"id"`
	SandboxID  string `json:"sandbox_id"`
	UserID     string `json:"user_id"`
	Kind       string `json:"kind"`
	Language   string `json:"language"`
	Command    string `json:"command"`
	ExitCode   int    `json:"exit_code"`
	Status     string `json:"status"`
	DurationMs int    `json:"duration_ms"`
	StartedAt  string `json:"started_at"`
}

func (c *Client) InsertSandboxRun(ctx context.Context, run SandboxRun) {
	_, err := c.pool.Exec(ctx, `INSERT INTO sandbox_runs (id,sandbox_id,user_id,kind,language,command,exit_code,status,duration_ms,started_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, run.ID, run.SandboxID, run.UserID, run.Kind, run.Language, run.Command, run.ExitCode, run.Status, run.DurationMs, run.StartedAt)
	if err != nil {
		slog.Warn("sandbox run insert failed", "err", err)
	}
}

type SandboxLog struct {
	SandboxID string `json:"sandbox_id"`
	RunID     string `json:"run_id,omitempty"`
	UserID    string `json:"user_id"`
	Stream    string `json:"stream"`
	Level     string `json:"level,omitempty"`
	Language  string `json:"language,omitempty"`
	Content   string `json:"content"`
}

func (c *Client) InsertSandboxLog(ctx context.Context, entry SandboxLog) {
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		slog.Warn("sandbox log transaction failed", "err", err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(1397772108)`); err != nil {
		slog.Warn("sandbox log ordering failed", "err", err)
		return
	}
	var runID any
	if entry.RunID != "" {
		runID = entry.RunID
	}
	_, err = tx.Exec(ctx, `INSERT INTO sandbox_logs (sandbox_id,run_id,user_id,stream,level,language,content) VALUES ($1,$2,$3,$4,$5,$6,$7)`, entry.SandboxID, runID, entry.UserID, entry.Stream, entry.Level, entry.Language, entry.Content)
	if err != nil {
		slog.Warn("sandbox log insert failed", "err", err)
		return
	}
	if err = tx.Commit(ctx); err != nil {
		slog.Warn("sandbox log commit failed", "err", err)
	}
}

// AccrueUsageMeters stores a whole report in one statement and charges it: a
// round trip per sample held a pool connection for the length of the report,
// and group commit on the workers makes reports larger. Only the sandbox's
// placed worker may report its usage (the join on host_id), and GREATEST keeps
// a retried sample from counting twice. Samples repeating a sandbox and minute
// are folded with max first, because one statement cannot update the same row
// twice.
//
// Charging: the seconds a report adds to a row are priced the way
// billing.Config.RatePerSec prices a running sandbox, at payg's latest
// effective rates (read here, so a new price applies without a restart):
// vCPU- and GiB-seconds at their rates when either is set, otherwise the
// seconds the sandbox ran at the flat rate (meters count vCPU-seconds only
// while it runs, so vCPU-seconds / vCPUs; memory when it has no vCPUs). Disk
// is not charged. The row keeps what it cost, RETURNING OLD gives what this
// report added, and the owners are debited by that in the same transaction,
// so a retried or concurrent report never charges the same seconds twice.
func (c *Client) AccrueUsageMeters(ctx context.Context, samples []metering.Sample) error {
	// Ids are checked here so the join uses the sandboxes primary key; one
	// malformed id would otherwise fail the whole statement.
	valid := make([]metering.Sample, 0, len(samples))
	for _, sample := range samples {
		if _, ok := sandboxKey(sample.SandboxID); !ok {
			slog.Warn(
				"rejected usage sample with malformed sandbox id",
				"sandbox_id", sample.SandboxID,
				"worker_id", sample.WorkerID,
			)
			continue
		}
		valid = append(valid, sample)
	}
	if len(valid) == 0 {
		return nil
	}
	body, err := json.Marshal(valid)
	if err != nil {
		return fmt.Errorf("encode usage meter batch: %w", err)
	}

	tx, err := c.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin usage meter batch: %w", err)
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, accrueUsageMetersQuery, body)
	if err != nil {
		return fmt.Errorf("accrue usage meter batch: %w", err)
	}
	type charge struct {
		SandboxID string
		UserID    string
		USD       float64
	}
	charges, err := pgx.CollectRows(rows, pgx.RowToStructByPos[charge])
	if err != nil {
		return fmt.Errorf("accrue usage meter batch: %w", err)
	}

	accepted := make(map[string]bool, len(charges))
	owed := make(map[string]float64)
	for _, ch := range charges {
		accepted[ch.SandboxID] = true
		if ch.USD > 0 {
			owed[ch.UserID] += ch.USD
		}
	}
	// Billing-exempt accounts keep the cost on their meter rows but aren't
	// debited.
	if len(owed) > 0 {
		exempt, err := billingExemptUsers(ctx, tx, owed)
		if err != nil {
			return err
		}
		for _, user := range exempt {
			delete(owed, user)
		}
	}
	if len(owed) > 0 {
		users := make([]string, 0, len(owed))
		amounts := make([]float64, 0, len(owed))
		for user, amount := range owed {
			users = append(users, user)
			amounts = append(amounts, amount)
		}
		// Profiles are locked in id order first: reports from different
		// workers can charge the same users, and locking them in whatever
		// order the update met them could deadlock two reports. NO KEY UPDATE
		// (what the balance update takes): the meter rows' foreign key holds
		// KEY SHARE on these profiles, and FOR UPDATE would wait on another
		// report's KEY SHARE while that report waits on ours.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM profiles WHERE id = ANY($1::uuid[]) ORDER BY id FOR NO KEY UPDATE`, users); err != nil {
			return fmt.Errorf("lock balances for usage charges: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE profiles p
			SET balance_usd = GREATEST(0::numeric, p.balance_usd - c.amount::numeric)
			FROM unnest($1::uuid[], $2::float8[]) AS c(id, amount)
			WHERE p.id = c.id`, users, amounts); err != nil {
			return fmt.Errorf("debit usage charges: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit usage meter batch: %w", err)
	}

	for _, sample := range valid {
		if !accepted[sample.SandboxID] {
			slog.Warn(
				"rejected usage sample from non-owning worker",
				"sandbox_id", sample.SandboxID,
				"worker_id", sample.WorkerID,
			)
		}
	}
	return nil
}

// accrueUsageMetersQuery upserts a report's samples (see AccrueUsageMeters)
// and returns, per stored row, its sandbox, owner and what this report charged.
// A new row is priced in full. A row already there gets the report's price for
// the whole minute scaled by the share of seconds it adds: every price is
// linear in vCPU-seconds (in GiB-seconds for memory, and for running time
// with no vCPUs), and the update sees the row's latest version.
const accrueUsageMetersQuery = `
	WITH rate AS (
		SELECT rate_execution_sec, rate_vcpu_sec, rate_gb_ram_sec
		FROM pricing_rates
		WHERE billing_model = 'payg' AND effective_from <= now()
		ORDER BY effective_from DESC, version DESC
		LIMIT 1
	),
	reported AS (
		SELECT
			s.user_id,s.id AS sandbox_id,s.billing_model,s.vcpus,s.memory_mb,u.bucket,
			max(u.vcpu_seconds) AS vcpu_seconds,max(u.ram_gb_seconds) AS ram_gb_seconds,
			max(u.disk_gb_seconds) AS disk_gb_seconds,
			coalesce(min(r.rate_execution_sec),0) AS flat_rate,
			coalesce(min(r.rate_vcpu_sec),0) AS vcpu_rate,
			coalesce(min(r.rate_gb_ram_sec),0) AS ram_rate
		FROM jsonb_to_recordset($1::jsonb) AS u(
			sandbox_id uuid,worker_id text,bucket timestamptz,
			vcpu_seconds float8,ram_gb_seconds float8,disk_gb_seconds float8
		)
		JOIN sandboxes s ON s.id=u.sandbox_id AND s.host_id=u.worker_id
		LEFT JOIN rate r ON true
		GROUP BY s.id,u.bucket
	),
	priced AS (
		SELECT *,
			-- RatePerSec: per vCPU and GiB when either rate is set and the size
			-- is known, otherwise the flat rate.
			(vcpu_rate > 0 OR ram_rate > 0) AND (vcpus > 0 OR memory_mb > 0) AS per_resource,
			CASE WHEN vcpus > 0 THEN vcpu_seconds / vcpus
				WHEN memory_mb > 0 THEN ram_gb_seconds / (memory_mb / 1024.0::float8)
				ELSE 0 END AS run_seconds
		FROM reported
	),
	stored AS (
		INSERT INTO usage_meters (
			user_id,sandbox_id,billing_model,bucket,
			vcpu_seconds,ram_gb_seconds,disk_gb_seconds,
			runtime_cost_usd,cpu_cost_usd,ram_cost_usd
		)
		SELECT
			user_id,sandbox_id,billing_model,bucket,
			vcpu_seconds,ram_gb_seconds,disk_gb_seconds,
			CASE WHEN per_resource THEN 0 ELSE run_seconds * flat_rate END,
			CASE WHEN per_resource THEN vcpu_seconds * vcpu_rate ELSE 0 END,
			CASE WHEN per_resource THEN ram_gb_seconds * ram_rate ELSE 0 END
		FROM priced
		ON CONFLICT (sandbox_id,bucket) DO UPDATE SET
			vcpu_seconds=GREATEST(usage_meters.vcpu_seconds,EXCLUDED.vcpu_seconds),
			ram_gb_seconds=GREATEST(usage_meters.ram_gb_seconds,EXCLUDED.ram_gb_seconds),
			disk_gb_seconds=GREATEST(usage_meters.disk_gb_seconds,EXCLUDED.disk_gb_seconds),
			runtime_cost_usd=coalesce(usage_meters.runtime_cost_usd,0) + EXCLUDED.runtime_cost_usd * CASE
				WHEN EXCLUDED.vcpu_seconds > 0
					THEN GREATEST(EXCLUDED.vcpu_seconds-usage_meters.vcpu_seconds,0) / EXCLUDED.vcpu_seconds
				WHEN EXCLUDED.ram_gb_seconds > 0
					THEN GREATEST(EXCLUDED.ram_gb_seconds-usage_meters.ram_gb_seconds,0) / EXCLUDED.ram_gb_seconds
				ELSE 0 END,
			cpu_cost_usd=coalesce(usage_meters.cpu_cost_usd,0) + CASE WHEN EXCLUDED.vcpu_seconds > 0
				THEN EXCLUDED.cpu_cost_usd
					* GREATEST(EXCLUDED.vcpu_seconds-usage_meters.vcpu_seconds,0) / EXCLUDED.vcpu_seconds
				ELSE 0 END,
			ram_cost_usd=coalesce(usage_meters.ram_cost_usd,0) + CASE WHEN EXCLUDED.ram_gb_seconds > 0
				THEN EXCLUDED.ram_cost_usd
					* GREATEST(EXCLUDED.ram_gb_seconds-usage_meters.ram_gb_seconds,0) / EXCLUDED.ram_gb_seconds
				ELSE 0 END
		RETURNING NEW.sandbox_id::text,NEW.user_id::text,
			coalesce(NEW.runtime_cost_usd,0)+coalesce(NEW.cpu_cost_usd,0)+coalesce(NEW.ram_cost_usd,0)
			- coalesce(OLD.runtime_cost_usd,0)-coalesce(OLD.cpu_cost_usd,0)-coalesce(OLD.ram_cost_usd,0)
	)
	SELECT * FROM stored`

// sandboxKey returns id for a lookup on the sandboxes primary key, or
// ok=false when id is not a sandbox id (see uuidKey).
func sandboxKey(id string) (string, bool) {
	return uuidKey(id)
}

// uuidKey returns id for a lookup on a uuid column's index, or ok=false when
// id is not a uuid. Matching column::text instead can use no index and reads
// the whole table on every call (98% RDS CPU at ~130 lifecycles/s, Oct 2026
// load test). Only the canonical lowercase form is accepted: it is the only
// form column::text ever matched.
func uuidKey(id string) (string, bool) {
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id {
		return "", false
	}
	return id, true
}

type SandboxRef struct {
	ID            string    `json:"id"`
	State         string    `json:"state"`
	UserID        string    `json:"user_id"`
	BillingModel  string    `json:"billing_model"`
	Image         string    `json:"image"`
	VCPUs         int       `json:"vcpus"`
	MemoryMB      int       `json:"memory_mb"`
	DiskGB        int       `json:"disk_gb"`
	Internet      bool      `json:"internet"`
	IdleTimeoutMs int       `json:"idle_timeout_ms"`
	Created       time.Time `json:"created_at"`
	LastUsed      time.Time `json:"last_used_at"`
	// PausedAt is when a paused sandbox paused (nil otherwise), and
	// PausedRetentionMs how long it is kept once paused (nil: the default).
	// Only GetSandbox reads them.
	PausedAt          *time.Time `json:"paused_at,omitempty"`
	PausedRetentionMs *int64     `json:"paused_retention_ms,omitempty"`
}

// GetSandbox fetches one sandbox row by id. ok=false when no row matches; a
// malformed id matches none and never reaches the database.
func (c *Client) GetSandbox(ctx context.Context, id string) (SandboxRef, bool, error) {
	key, ok := sandboxKey(id)
	if !ok {
		return SandboxRef{}, false, nil
	}
	var ref SandboxRef
	err := c.pool.QueryRow(ctx, `SELECT id::text,state,user_id::text,COALESCE(billing_model,'payg'),COALESCE(image,'alpine'),COALESCE(vcpus,0),COALESCE(memory_mb,0),COALESCE(disk_gb,0),COALESCE(internet,true),idle_timeout_ms,created_at,COALESCE(last_used_at,created_at),paused_at,paused_retention_ms::bigint FROM sandboxes WHERE id=$1::uuid`, key).
		Scan(&ref.ID, &ref.State, &ref.UserID, &ref.BillingModel, &ref.Image, &ref.VCPUs, &ref.MemoryMB, &ref.DiskGB, &ref.Internet, &ref.IdleTimeoutMs, &ref.Created, &ref.LastUsed, &ref.PausedAt, &ref.PausedRetentionMs)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SandboxRef{}, false, nil
		}
		return SandboxRef{}, false, fmt.Errorf("get sandbox: %w", err)
	}
	return ref, true, nil
}

func (c *Client) ListSandboxesByState(ctx context.Context, states []string) ([]SandboxRef, error) {
	rows, err := c.pool.Query(ctx, `SELECT id::text,state,user_id::text,COALESCE(billing_model,'payg'),COALESCE(image,'alpine'),COALESCE(vcpus,0),COALESCE(memory_mb,0),COALESCE(disk_gb,0),COALESCE(internet,true),idle_timeout_ms,created_at,COALESCE(last_used_at,created_at) FROM sandboxes WHERE state=ANY($1)`, states)
	if err != nil {
		return nil, fmt.Errorf("list sandboxes by state: %w", err)
	}
	defer rows.Close()
	refs := make([]SandboxRef, 0)
	for rows.Next() {
		var ref SandboxRef
		if err := rows.Scan(&ref.ID, &ref.State, &ref.UserID, &ref.BillingModel, &ref.Image, &ref.VCPUs, &ref.MemoryMB, &ref.DiskGB, &ref.Internet, &ref.IdleTimeoutMs, &ref.Created, &ref.LastUsed); err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}

// billingExemptUsers returns which of the owed users are billing-exempt
// (account_limits.billing_exempt). The column is looked for first: before the
// platform migration that adds it, querying it would abort the transaction.
func billingExemptUsers(ctx context.Context, tx pgx.Tx, owed map[string]float64) ([]string, error) {
	var haveColumn bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_name = 'account_limits' AND column_name = 'billing_exempt'
			  AND table_schema = ANY(current_schemas(false)))`).Scan(&haveColumn); err != nil {
		return nil, fmt.Errorf("look for billing exemptions: %w", err)
	}
	if !haveColumn {
		return nil, nil
	}
	users := make([]string, 0, len(owed))
	for user := range owed {
		users = append(users, user)
	}
	rows, err := tx.Query(ctx, `
		SELECT user_id::text FROM account_limits
		WHERE billing_exempt AND user_id = ANY($1::uuid[])`, users)
	if err != nil {
		return nil, fmt.Errorf("read billing exemptions: %w", err)
	}
	exempt, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read billing exemptions: %w", err)
	}
	return exempt, nil
}
