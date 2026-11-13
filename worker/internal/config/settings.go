package config

import (
	"fmt"
	"log/slog"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// Every worker setting is an environment variable, read once at startup by
// Load. A malformed or out-of-range value is ignored: the default is used and
// Config.Warnings names the setting. The one exception is WORKER_JAILER, which
// host startup checks and refuses, so a typo can never turn the jail off.

// Jail is the per-VM jail (host.enableJail).
type Jail struct {
	Mode       string // WORKER_JAILER: "" or "on" (the default), "restore-only", "off"
	JailerPath string // JAILER_PATH; "" = the jailer in the Firecracker assets
	BaseDir    string // JAIL_BASE_DIR; "" = jail/ under the writable disk root
	AssetsDir  string // JAIL_ASSETS_DIR; "" = jail-assets/ under the writable disk root
	UIDBase    int    // JAIL_UID_BASE
}

// Capacity is what the worker offers the orchestrator and how far it
// over-commits it.
type Capacity struct {
	AllocatableVCPUs        int     // WORKER_ALLOCATABLE_VCPUS (default: the host's CPUs)
	CPUOvercommitRatio      float64 // WORKER_CPU_OVERCOMMIT_RATIO
	MaxSessions             int     // WORKER_MAX_SESSIONS
	SlotCount               int     // SLOT_COUNT; 0 = vCPUs × CPU ratio, at most MaxSessions
	MaxConcurrentProvisions int     // MAX_CONCURRENT_PROVISIONS (default: the host's CPUs)
	AllocatableMemoryMB     int     // WORKER_ALLOCATABLE_MEMORY_MB; 0 = unset (no registration)
	MemoryOvercommitRatio   float64 // WORKER_MEMORY_OVERCOMMIT_RATIO
	DiskCapGB               int     // WORKER_DISK_CAP_GB; 0 = no cap
	DiskReserveGB           int     // WORKER_DISK_RESERVE_GB
	DiskOvercommitRatio     float64 // WORKER_DISK_OVERCOMMIT_RATIO
}

// Identity is who the worker is and whom it talks to.
type Identity struct {
	ID              string // WORKER_ID
	Pool            string // WORKER_POOL
	AdvertiseURL    string // WORKER_ADVERTISE_URL: where callers reach this worker
	Bind            string // WORKER_BIND
	Token           string // WORKER_TOKEN: every call to the worker presents it
	OrchestratorURL string // ORCHESTRATOR_URL; "" = no registration
	ControlPlaneURL string // CONTROL_PLANE_INTERNAL_URL: usage reports and the model relay
}

// Images is where sandbox images and their templates come from.
type Images struct {
	TemplateSource   string // TEMPLATE_SOURCE: "build" (the default) or "prebuilt"
	DefaultRelease   string // DEFAULT_TEMPLATE_RELEASE (prebuilt); "" = the store's active release
	TemplateCacheDir string // TEMPLATE_CACHE_DIR (prebuilt); "" = template-cache/ under the root
	Pinned           string // WORKER_IMAGES: image=version@sha256,... (ops/worker/images.lock)
	Dir              string // WORKER_IMAGES_DIR; "" = images/ under the root
	AgentSizes       string // WORKER_AGENT_SIZES
}

// Blob is the Azure Blob account that holds templates, images and checkpoints.
type Blob struct {
	Account   string // BLOB_STORAGE_ACCOUNT; "" = no Blob
	Key       string // BLOB_SECRET_KEY
	Container string // BLOB_CONTAINER_NAME
}

// S3 is the AWS storage an AWS worker uses instead of Blob. Credentials come
// from the instance role, never the environment.
type S3 struct {
	Region           string // S3_REGION (default us-east-1)
	AssetsBucket     string // S3_ASSETS_BUCKET: images and templates; "" = Blob
	CheckpointBucket string // S3_CHECKPOINT_BUCKET: paused sandboxes; "" = Blob
}

// Checkpoints are durable copies of paused sandboxes, in S3 or Blob.
type Checkpoints struct {
	Enabled   bool   // SANDBOX_CHECKPOINTS_ENABLED: on unless "false" (and only with S3 or Blob)
	Container string // SANDBOX_CHECKPOINT_CONTAINER_NAME (default: BLOB_CONTAINER_NAME)
	Prefix    string // SANDBOX_CHECKPOINT_PREFIX
}

// Sessions tunes sandbox sessions.
type Sessions struct {
	MaxTerminals   int            // WORKER_MAX_TERMINALS_PER_SANDBOX
	AgentBusyGrace *time.Duration // AGENT_BUSY_GRACE; nil = the session default, 0 = off
}

// Services are the worker's side services.
type Services struct {
	GitProxyUpstream string // GIT_PROXY_UPSTREAM
	IDEBinary        string // IDE_BINARY
	IDEWorkspace     string // IDE_WORKSPACE
	IDEPort          uint16 // IDE_PORT
	LogIngestURL     string // WORKER_LOG_INGEST_URL; "" = no guest output collection
	LogSpoolDir      string // WORKER_LOG_SPOOL_DIR; "" = logs/pending/ under the root
	PprofAddr        string // WORKER_PPROF_ADDR; "" = no profiler
}

// Shutdown is how long a stopping worker spends pausing its sandboxes.
type Shutdown struct {
	GracePeriod      time.Duration // SHUTDOWN_GRACE_PERIOD_SECONDS
	PauseConcurrency int           // SHUTDOWN_PAUSE_CONCURRENCY
}

// Log is the log output.
type Log struct {
	Debug bool // LOG_LEVEL: "info" (the default) or "debug"
	Text  bool // LOG_FORMAT: "json" (the default) or "text"
}

// Builder is the template-builder's own settings (LoadBuilder).
type Builder struct {
	BuildAgents       bool   // BUILD_AGENTS
	BuildStandard     bool   // BUILD_STANDARD (default: not BUILD_AGENTS)
	BuildMicro        bool   // BUILD_MICRO (default: not BUILD_AGENTS)
	StandardProvision string // STANDARD_PROVISION
	BuildDir          string // TEMPLATE_BUILD_DIR; "" = build/ under the snapshot dir
	Store             string // TEMPLATE_STORE: "blob" (the default, with an account) or "local"
	StoreDir          string // TEMPLATE_STORE_DIR; "" = template-store/ under the root
}

// hostPaths are the path settings as given; PrepareHost resolves them.
type hostPaths struct {
	root, assets, firecracker, kernel, socketDir, snapshotDir string
	activeDiskBackend, activeDiskDir, activeDiskCloneMode     string
}

func load(getenv func(string) string) *Config {
	r := &reader{getenv: getenv}
	cpus := runtime.NumCPU()
	c := &Config{
		HostValidationMode: r.oneOf("HOST_VALIDATION_MODE", "strict", "warn"),
		FCRunUID:           r.integer("FC_RUN_UID", 0),
		FCRunGID:           r.integer("FC_RUN_GID", 0),
		paths: hostPaths{
			root:                r.raw("ROOT_DIRECTORY"),
			assets:              r.str("ASSETS_PATH", ""),
			firecracker:         r.str("FIRECRACKER_BINARY", ""),
			kernel:              r.str("KERNEL_PATH", ""),
			socketDir:           r.str("SOCKET_DIR", ""),
			snapshotDir:         r.str("SNAPSHOT_DIR", "/dev/shm/fc-snapshots"),
			activeDiskBackend:   strings.ToLower(r.str("ACTIVE_DISK_BACKEND", "")),
			activeDiskDir:       r.str("ACTIVE_DISK_DIR", ""),
			activeDiskCloneMode: r.raw("ACTIVE_DISK_CLONE_MODE"),
		},
		Jail: Jail{
			Mode:       r.str("WORKER_JAILER", ""),
			JailerPath: r.str("JAILER_PATH", ""),
			BaseDir:    r.str("JAIL_BASE_DIR", ""),
			AssetsDir:  r.str("JAIL_ASSETS_DIR", ""),
			UIDBase:    r.positive("JAIL_UID_BASE", 100000),
		},
		Capacity: Capacity{
			AllocatableVCPUs:        r.positive("WORKER_ALLOCATABLE_VCPUS", cpus),
			CPUOvercommitRatio:      r.ratio("WORKER_CPU_OVERCOMMIT_RATIO", 4),
			MaxSessions:             r.positive("WORKER_MAX_SESSIONS", 200),
			SlotCount:               r.positive("SLOT_COUNT", 0),
			MaxConcurrentProvisions: r.positive("MAX_CONCURRENT_PROVISIONS", cpus),
			AllocatableMemoryMB:     r.positive("WORKER_ALLOCATABLE_MEMORY_MB", 0),
			MemoryOvercommitRatio:   r.ratio("WORKER_MEMORY_OVERCOMMIT_RATIO", 1),
			DiskCapGB:               r.positive("WORKER_DISK_CAP_GB", 0),
			DiskReserveGB:           r.positive("WORKER_DISK_RESERVE_GB", 0),
			DiskOvercommitRatio:     r.ratio("WORKER_DISK_OVERCOMMIT_RATIO", 1),
		},
		Identity: Identity{
			ID:              r.raw("WORKER_ID"),
			Pool:            r.raw("WORKER_POOL"),
			AdvertiseURL:    r.raw("WORKER_ADVERTISE_URL"),
			Bind:            r.rawOr("WORKER_BIND", plane.DefaultAgentAddr),
			Token:           r.raw("WORKER_TOKEN"),
			OrchestratorURL: r.raw("ORCHESTRATOR_URL"),
			ControlPlaneURL: r.raw("CONTROL_PLANE_INTERNAL_URL"),
		},
		Images: Images{
			TemplateSource:   r.oneOf("TEMPLATE_SOURCE", "build", "prebuilt"),
			DefaultRelease:   r.str("DEFAULT_TEMPLATE_RELEASE", ""),
			TemplateCacheDir: r.str("TEMPLATE_CACHE_DIR", ""),
			Pinned:           r.str("WORKER_IMAGES", ""),
			Dir:              r.str("WORKER_IMAGES_DIR", ""),
			AgentSizes:       r.str("WORKER_AGENT_SIZES", "2cpu-4gb,2cpu-8gb"),
		},
		Blob: Blob{
			Account:   r.str("BLOB_STORAGE_ACCOUNT", ""),
			Key:       r.str("BLOB_SECRET_KEY", ""),
			Container: r.str("BLOB_CONTAINER_NAME", ""),
		},
		S3: S3{
			Region:           r.str("S3_REGION", "us-east-1"),
			AssetsBucket:     r.str("S3_ASSETS_BUCKET", ""),
			CheckpointBucket: r.str("S3_CHECKPOINT_BUCKET", ""),
		},
		Sessions: Sessions{
			MaxTerminals:   r.positive("WORKER_MAX_TERMINALS_PER_SANDBOX", 8),
			AgentBusyGrace: r.duration("AGENT_BUSY_GRACE"),
		},
		Services: Services{
			GitProxyUpstream: r.str("GIT_PROXY_UPSTREAM", "https://github.com"),
			IDEBinary:        r.str("IDE_BINARY", "/opt/openvscode-server/bin/openvscode-server"),
			IDEWorkspace:     r.str("IDE_WORKSPACE", "/workspace"),
			IDEPort:          r.port("IDE_PORT", plane.DefaultIDEPort),
			LogIngestURL:     r.str("WORKER_LOG_INGEST_URL", ""),
			LogSpoolDir:      r.str("WORKER_LOG_SPOOL_DIR", ""),
			PprofAddr:        r.str("WORKER_PPROF_ADDR", ""),
		},
		Shutdown: Shutdown{
			GracePeriod:      time.Duration(r.positive("SHUTDOWN_GRACE_PERIOD_SECONDS", 300)) * time.Second,
			PauseConcurrency: r.positive("SHUTDOWN_PAUSE_CONCURRENCY", 4),
		},
		Log: Log{
			Debug: r.oneOf("LOG_LEVEL", "info", "debug") == "debug",
			Text:  r.oneOf("LOG_FORMAT", "json", "text") == "text",
		},
	}
	c.Checkpoints = Checkpoints{
		Enabled:   r.notFalse("SANDBOX_CHECKPOINTS_ENABLED"),
		Container: r.str("SANDBOX_CHECKPOINT_CONTAINER_NAME", c.Blob.Container),
		Prefix:    r.str("SANDBOX_CHECKPOINT_PREFIX", "sandbox-checkpoints"),
	}
	c.Warnings = r.warnings
	return c
}

func loadBuilder(getenv func(string) string) (Builder, []string) {
	r := &reader{getenv: getenv}
	b := Builder{BuildAgents: r.boolean("BUILD_AGENTS", false)}
	b.BuildStandard = r.boolean("BUILD_STANDARD", !b.BuildAgents)
	b.BuildMicro = r.boolean("BUILD_MICRO", !b.BuildAgents)
	b.StandardProvision = r.str("STANDARD_PROVISION", "")
	b.BuildDir = r.str("TEMPLATE_BUILD_DIR", "")
	b.Store = r.oneOf("TEMPLATE_STORE", "blob", "local")
	b.StoreDir = r.str("TEMPLATE_STORE_DIR", "")
	return b, r.warnings
}

// LogAttrs describes the settings for the startup log; secrets show only
// whether they are set.
func (c *Config) LogAttrs() []any {
	return []any{
		slog.Group("identity", "worker_id", c.Identity.ID, "pool", c.Identity.Pool, "bind", c.Identity.Bind,
			"advertise_url", c.Identity.AdvertiseURL, "orchestrator_url", c.Identity.OrchestratorURL,
			"control_plane_url", c.Identity.ControlPlaneURL, "token", isSet(c.Identity.Token)),
		slog.Group("capacity", "vcpus", c.Capacity.AllocatableVCPUs, "cpu_overcommit", c.Capacity.CPUOvercommitRatio,
			"max_sessions", c.Capacity.MaxSessions, "slot_count", c.Capacity.SlotCount,
			"memory_mb", c.Capacity.AllocatableMemoryMB, "memory_overcommit", c.Capacity.MemoryOvercommitRatio,
			"disk_cap_gb", c.Capacity.DiskCapGB, "disk_reserve_gb", c.Capacity.DiskReserveGB,
			"disk_overcommit", c.Capacity.DiskOvercommitRatio, "max_provisions", c.Capacity.MaxConcurrentProvisions),
		slog.Group("images", "template_source", c.Images.TemplateSource, "pinned", c.Images.Pinned,
			"agent_sizes", c.Images.AgentSizes, "dir", c.Images.Dir),
		slog.Group("blob", "account", c.Blob.Account, "container", c.Blob.Container, "key", isSet(c.Blob.Key)),
		slog.Group("s3", "region", c.S3.Region, "assets_bucket", c.S3.AssetsBucket, "checkpoint_bucket", c.S3.CheckpointBucket),
		slog.Group("checkpoints", "enabled", c.Checkpoints.Enabled, "container", c.Checkpoints.Container, "prefix", c.Checkpoints.Prefix),
		slog.Group("jail", "mode", orDefault(c.Jail.Mode, "on"), "uid_base", c.Jail.UIDBase),
		slog.Group("shutdown", "grace_period", c.Shutdown.GracePeriod.String(), "pause_concurrency", c.Shutdown.PauseConcurrency),
		slog.Group("services", "log_ingest_url", c.Services.LogIngestURL, "ide_port", c.Services.IDEPort,
			"git_proxy_upstream", c.Services.GitProxyUpstream, "pprof_addr", c.Services.PprofAddr),
		"host_validation", c.HostValidationMode,
	}
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func isSet(secret string) string {
	if secret == "" {
		return "unset"
	}
	return "set"
}

// reader reads settings, noting each value it ignores.
type reader struct {
	getenv   func(string) string
	warnings []string
}

func (r *reader) ignore(key, value, want string, using any) {
	r.warnings = append(r.warnings, fmt.Sprintf("%s=%q ignored: want %s; using %v", key, value, want, using))
}

// raw is the value exactly as set (identities, URLs and tokens are not trimmed).
func (r *reader) raw(key string) string { return r.getenv(key) }

func (r *reader) rawOr(key, def string) string {
	if v := r.getenv(key); v != "" {
		return v
	}
	return def
}

func (r *reader) str(key, def string) string {
	if v := strings.TrimSpace(r.getenv(key)); v != "" {
		return v
	}
	return def
}

func (r *reader) oneOf(key, def string, others ...string) string {
	v := strings.TrimSpace(r.getenv(key))
	if v == "" || v == def {
		return def
	}
	for _, allowed := range others {
		if v == allowed {
			return v
		}
	}
	r.ignore(key, v, strings.Join(append([]string{def}, others...), " or "), def)
	return def
}

// positive is a whole number above 0. Setting the default itself (e.g. 0 for
// an optional cap) is not a mistake.
func (r *reader) positive(key string, def int) int {
	v := strings.TrimSpace(r.getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err == nil && (n > 0 || n == def) {
		return n
	}
	r.ignore(key, v, "a whole number above 0", def)
	return def
}

func (r *reader) integer(key string, def int) int {
	v := strings.TrimSpace(r.getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		r.ignore(key, v, "a whole number", def)
		return def
	}
	return n
}

// ratio is an over-commit ratio: a number of at least 1.
func (r *reader) ratio(key string, def float64) float64 {
	v := strings.TrimSpace(r.getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || !(n >= 1) { // also refuses NaN
		r.ignore(key, v, "a number of at least 1", def)
		return def
	}
	return n
}

func (r *reader) port(key string, def uint16) uint16 {
	v := strings.TrimSpace(r.getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 65535 {
		r.ignore(key, v, "a port from 1 to 65535", def)
		return def
	}
	return uint16(n)
}

// duration is a Go duration ("15m"); "0" is allowed. Unset is nil.
func (r *reader) duration(key string) *time.Duration {
	v := strings.TrimSpace(r.getenv(key))
	if v == "" {
		return nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		r.ignore(key, v, "a duration such as 15m (0 turns it off)", "the default")
		return nil
	}
	return &d
}

func (r *reader) boolean(key string, def bool) bool {
	v := strings.TrimSpace(r.getenv(key))
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		r.ignore(key, v, "true or false", def)
		return def
	}
	return b
}

// notFalse is on unless set to "false"; another value is kept as on, with a
// warning, because only "false" has ever switched it off.
func (r *reader) notFalse(key string) bool {
	switch v := strings.TrimSpace(r.getenv(key)); v {
	case "", "true":
		return true
	case "false":
		return false
	default:
		r.ignore(key, v, "true or false", true)
		return true
	}
}
