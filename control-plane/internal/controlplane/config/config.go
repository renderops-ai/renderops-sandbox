package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Config contains the control plane's database, API, and worker-connection settings.
type Config struct {
	DatabaseURL string
	Port        string
	LogLevel    string
	LogFormat   string

	OrchestratorURL        string
	OrchestratorToken      string
	WorkerToken            string
	TerminalAllowedOrigins []string
	PreviewDomain          string
	// SecretsEncryptionKey decrypts users' saved model provider credentials
	// (internal/secrets) for the model relay. Empty disables model access.
	SecretsEncryptionKey string

	AgentRunner AgentRunner
	Uploads     Uploads
	Wake        Wake
}

// Uploads configures CLI folder uploads (internal/uploads): a bucket that
// clients PUT archives to through short-lived signed URLs. On AWS that is the
// S3 bucket UPLOADS_S3_BUCKET (region UPLOADS_S3_REGION, default us-east-1),
// signed with the machine's instance role. Otherwise it is off
// unless UPLOADS_CONTAINER_NAME is set; then UPLOADS_BLOB_ACCOUNT and
// UPLOADS_BLOB_KEY (the account's shared key, used to sign the URLs) are
// required. They name a storage account used only for uploads, never the
// workers' checkpoint/template account (BLOB_STORAGE_ACCOUNT/BLOB_SECRET_KEY):
// a SAS signed with a key can reach everything that key can, so the BLOB_*
// variables are deliberately not read here.
type Uploads struct {
	Account    string
	AccountKey string
	Container  string
	S3Bucket   string // set: uploads live in S3, not Blob
	S3Region   string
	MaxBytes   int64
}

// Enabled reports whether uploads are configured.
func (u Uploads) Enabled() bool {
	return u.Container != "" || u.S3Bucket != ""
}

// Wake configures starting stopped workers on demand (internal/wake): when a
// create or resume finds no capacity, the EC2 instances listed in
// WAKE_WORKER_INSTANCE_IDS (comma-separated) that are stopped are started,
// with this machine's instance role, in WAKE_WORKER_REGION (default
// us-east-1). Off when the list is empty.
type Wake struct {
	WorkerInstanceIDs []string
	Region            string
}

// Enabled reports whether stopped workers are started on demand.
func (w Wake) Enabled() bool { return len(w.WorkerInstanceIDs) > 0 }

var instanceIDPattern = regexp.MustCompile(`^i-[0-9a-f]{8,17}$`)

// loadWake reads the WAKE_* settings; a malformed instance ID fails closed.
func loadWake() (Wake, error) {
	var ids []string
	for _, id := range strings.Split(os.Getenv("WAKE_WORKER_INSTANCE_IDS"), ",") {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if !instanceIDPattern.MatchString(id) {
			return Wake{}, fmt.Errorf("WAKE_WORKER_INSTANCE_IDS: %q is not an EC2 instance ID", id)
		}
		ids = append(ids, id)
	}
	region := strings.TrimSpace(os.Getenv("WAKE_WORKER_REGION"))
	if region == "" {
		region = "us-east-1"
	}
	return Wake{WorkerInstanceIDs: ids, Region: region}, nil
}

// AgentRunner configures the agent-session runner (internal/agentsession),
// which claims sessions from the platform's queue and drives Claude Code in
// each session's sandbox. Off unless AGENT_RUNNER_ENABLED=true.
type AgentRunner struct {
	Enabled bool
	// PlatformInternalURL is the platform's base URL on the compose network.
	PlatformInternalURL string
	// WorkerToken authenticates the runner to the platform's internal
	// agent-session API (AGENT_WORKER_TOKEN, shared with the platform).
	WorkerToken string
	Concurrency int
	TurnTimeout time.Duration
}

const (
	defaultPlatformInternalURL = "http://platform:3000"
	defaultAgentConcurrency    = 4
	defaultAgentTurnTimeout    = 45 * time.Minute
	minAgentWorkerTokenLength  = 32
)

// Load reads only control-plane settings. It performs no worker host or asset
// validation, so the control plane remains independent of Firecracker.
func Load() (*Config, error) {
	cfg := &Config{
		DatabaseURL:            strings.TrimSpace(os.Getenv("DATABASE_URL")),
		Port:                   defaultString(strings.TrimSpace(os.Getenv("PORT")), "8080"),
		LogLevel:               defaultString(strings.TrimSpace(os.Getenv("LOG_LEVEL")), "info"),
		LogFormat:              defaultString(strings.TrimSpace(os.Getenv("LOG_FORMAT")), "json"),
		OrchestratorURL:        strings.TrimRight(strings.TrimSpace(os.Getenv("ORCHESTRATOR_URL")), "/"),
		OrchestratorToken:      strings.TrimSpace(os.Getenv("ORCHESTRATOR_TOKEN")),
		WorkerToken:            strings.TrimSpace(os.Getenv("WORKER_TOKEN")),
		TerminalAllowedOrigins: splitCSV(os.Getenv("TERMINAL_ALLOWED_ORIGINS")),
		PreviewDomain:          defaultString(strings.TrimSpace(os.Getenv("PREVIEW_DOMAIN")), "dev-sandbox.renderops.com"),
		SecretsEncryptionKey:   strings.TrimSpace(os.Getenv("SECRETS_ENCRYPTION_KEY")),
	}

	if cfg.DatabaseURL == "" {
		return nil, errors.New("DATABASE_URL must be set")
	}
	if cfg.OrchestratorURL == "" {
		return nil, errors.New("ORCHESTRATOR_URL must be set")
	}
	if cfg.OrchestratorToken == "" {
		return nil, errors.New("ORCHESTRATOR_TOKEN must be set")
	}
	if cfg.WorkerToken == "" {
		return nil, errors.New("WORKER_TOKEN must be set")
	}
	runner, err := loadAgentRunner(cfg.SecretsEncryptionKey)
	if err != nil {
		return nil, err
	}
	cfg.AgentRunner = runner
	uploads, err := loadUploads()
	if err != nil {
		return nil, err
	}
	cfg.Uploads = uploads
	wake, err := loadWake()
	if err != nil {
		return nil, err
	}
	cfg.Wake = wake
	return cfg, nil
}

var (
	storageAccountPattern   = regexp.MustCompile(`^[a-z0-9]{3,24}$`)
	storageContainerPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)
)

const (
	defaultUploadMaxBytes = 500 << 20
	minUploadMaxBytes     = 1 << 20
	maxUploadMaxBytes     = 5000 << 20
)

// loadUploads reads the UPLOADS_* settings. When uploads are on every
// setting must be valid (fail closed).
func loadUploads() (Uploads, error) {
	if bucket := strings.TrimSpace(os.Getenv("UPLOADS_S3_BUCKET")); bucket != "" {
		if !s3BucketPattern.MatchString(bucket) || strings.Contains(bucket, "..") {
			return Uploads{}, fmt.Errorf("UPLOADS_S3_BUCKET %q is not a valid S3 bucket name", bucket)
		}
		region := strings.TrimSpace(os.Getenv("UPLOADS_S3_REGION"))
		if region == "" {
			region = "us-east-1"
		}
		uploads := Uploads{S3Bucket: bucket, S3Region: region}
		return uploads, loadUploadMaxBytes(&uploads)
	}
	container := strings.TrimSpace(os.Getenv("UPLOADS_CONTAINER_NAME"))
	if container == "" {
		return Uploads{}, nil
	}
	uploads := Uploads{
		Account:    strings.TrimSpace(os.Getenv("UPLOADS_BLOB_ACCOUNT")),
		AccountKey: strings.TrimSpace(os.Getenv("UPLOADS_BLOB_KEY")),
		Container:  container,
		MaxBytes:   defaultUploadMaxBytes,
	}
	if !storageContainerPattern.MatchString(container) || strings.Contains(container, "--") {
		return Uploads{}, fmt.Errorf("UPLOADS_CONTAINER_NAME %q is not a valid Azure Blob container name", container)
	}
	if !storageAccountPattern.MatchString(uploads.Account) {
		return Uploads{}, errors.New("UPLOADS_BLOB_ACCOUNT must be set to the uploads storage account name when UPLOADS_CONTAINER_NAME is set")
	}
	if uploads.AccountKey == "" {
		return Uploads{}, errors.New("UPLOADS_BLOB_KEY must be set when UPLOADS_CONTAINER_NAME is set")
	}
	if err := loadUploadMaxBytes(&uploads); err != nil {
		return Uploads{}, err
	}
	return uploads, nil
}

// s3BucketPattern is S3's bucket naming rule (3-63 lower-case letters,
// digits, dots and hyphens, starting and ending with a letter or digit).
var s3BucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// loadUploadMaxBytes reads UPLOADS_MAX_BYTES (default 500 MiB).
func loadUploadMaxBytes(uploads *Uploads) error {
	uploads.MaxBytes = defaultUploadMaxBytes
	if raw := strings.TrimSpace(os.Getenv("UPLOADS_MAX_BYTES")); raw != "" {
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || value < minUploadMaxBytes || value > maxUploadMaxBytes {
			return fmt.Errorf("UPLOADS_MAX_BYTES must be a byte count from %d to %d, got %q", int64(minUploadMaxBytes), int64(maxUploadMaxBytes), raw)
		}
		uploads.MaxBytes = value
	}
	return nil
}

// loadAgentRunner reads the AGENT_* settings. When the runner is enabled every
// setting must be valid (fail closed); when it is off they are not read.
func loadAgentRunner(secretsKey string) (AgentRunner, error) {
	enabled := false
	if raw := strings.TrimSpace(os.Getenv("AGENT_RUNNER_ENABLED")); raw != "" {
		value, err := strconv.ParseBool(raw)
		if err != nil {
			return AgentRunner{}, fmt.Errorf("AGENT_RUNNER_ENABLED must be true or false: %w", err)
		}
		enabled = value
	}
	if !enabled {
		return AgentRunner{}, nil
	}

	runner := AgentRunner{
		Enabled:             true,
		PlatformInternalURL: strings.TrimRight(defaultString(strings.TrimSpace(os.Getenv("PLATFORM_INTERNAL_URL")), defaultPlatformInternalURL), "/"),
		WorkerToken:         strings.TrimSpace(os.Getenv("AGENT_WORKER_TOKEN")),
		Concurrency:         defaultAgentConcurrency,
		TurnTimeout:         defaultAgentTurnTimeout,
	}
	platformURL, err := url.Parse(runner.PlatformInternalURL)
	if err != nil || (platformURL.Scheme != "http" && platformURL.Scheme != "https") || platformURL.Host == "" ||
		platformURL.User != nil || platformURL.RawQuery != "" {
		return AgentRunner{}, fmt.Errorf("PLATFORM_INTERNAL_URL %q must be an absolute http(s) URL without credentials", runner.PlatformInternalURL)
	}
	if len(runner.WorkerToken) < minAgentWorkerTokenLength || strings.ContainsAny(runner.WorkerToken, " \t\r\n") {
		return AgentRunner{}, fmt.Errorf("AGENT_WORKER_TOKEN must be set to at least %d characters when AGENT_RUNNER_ENABLED=true", minAgentWorkerTokenLength)
	}
	if secretsKey == "" {
		// Agent sessions reach their model only through model access.
		return AgentRunner{}, errors.New("SECRETS_ENCRYPTION_KEY must be set when AGENT_RUNNER_ENABLED=true")
	}
	if raw := strings.TrimSpace(os.Getenv("AGENT_RUNNER_CONCURRENCY")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 64 {
			return AgentRunner{}, fmt.Errorf("AGENT_RUNNER_CONCURRENCY must be an integer from 1 to 64, got %q", raw)
		}
		runner.Concurrency = value
	}
	if raw := strings.TrimSpace(os.Getenv("AGENT_TURN_TIMEOUT")); raw != "" {
		value, err := time.ParseDuration(raw)
		if err != nil || value < time.Minute || value > 6*time.Hour {
			return AgentRunner{}, fmt.Errorf("AGENT_TURN_TIMEOUT must be a duration from 1m to 6h, got %q", raw)
		}
		runner.TurnTimeout = value
	}
	return runner, nil
}

func splitCSV(value string) []string {
	var values []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			values = append(values, item)
		}
	}
	return values
}

func defaultString(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
