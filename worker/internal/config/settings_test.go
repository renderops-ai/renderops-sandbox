package config

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

func envOf(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

// With nothing set, every setting has its documented default and nothing is
// reported.
func TestSettingsDefaults(t *testing.T) {
	c := load(envOf(nil))
	if len(c.Warnings) != 0 {
		t.Fatalf("warnings with nothing set: %v", c.Warnings)
	}
	cpus := runtime.NumCPU()
	checks := map[string][2]any{
		"HostValidationMode":      {c.HostValidationMode, "strict"},
		"FCRunUID":                {c.FCRunUID, 0},
		"snapshotDir":             {c.paths.snapshotDir, "/dev/shm/fc-snapshots"},
		"Jail.Mode":               {c.Jail.Mode, ""},
		"Jail.UIDBase":            {c.Jail.UIDBase, 100000},
		"AllocatableVCPUs":        {c.Capacity.AllocatableVCPUs, cpus},
		"CPUOvercommitRatio":      {c.Capacity.CPUOvercommitRatio, 4.0},
		"MaxSessions":             {c.Capacity.MaxSessions, 200},
		"SlotCount":               {c.Capacity.SlotCount, 0},
		"MaxConcurrentProvisions": {c.Capacity.MaxConcurrentProvisions, cpus},
		"AllocatableMemoryMB":     {c.Capacity.AllocatableMemoryMB, 0},
		"MemoryOvercommitRatio":   {c.Capacity.MemoryOvercommitRatio, 1.0},
		"DiskCapGB":               {c.Capacity.DiskCapGB, 0},
		"DiskReserveGB":           {c.Capacity.DiskReserveGB, 0},
		"DiskOvercommitRatio":     {c.Capacity.DiskOvercommitRatio, 1.0},
		"Bind":                    {c.Identity.Bind, plane.DefaultAgentAddr},
		"TemplateSource":          {c.Images.TemplateSource, "build"},
		"AgentSizes":              {c.Images.AgentSizes, "2cpu-4gb,2cpu-8gb"},
		"Checkpoints.Enabled":     {c.Checkpoints.Enabled, true},
		"Checkpoints.Prefix":      {c.Checkpoints.Prefix, "sandbox-checkpoints"},
		"MaxTerminals":            {c.Sessions.MaxTerminals, 8},
		"AgentBusyGrace":          {c.Sessions.AgentBusyGrace == nil, true},
		"GitProxyUpstream":        {c.Services.GitProxyUpstream, "https://github.com"},
		"IDEBinary":               {c.Services.IDEBinary, "/opt/openvscode-server/bin/openvscode-server"},
		"IDEWorkspace":            {c.Services.IDEWorkspace, "/workspace"},
		"IDEPort":                 {c.Services.IDEPort, plane.DefaultIDEPort},
		"GracePeriod":             {c.Shutdown.GracePeriod, 300 * time.Second},
		"PauseConcurrency":        {c.Shutdown.PauseConcurrency, 4},
		"Log.Debug":               {c.Log.Debug, false},
		"Log.Text":                {c.Log.Text, false},
	}
	for name, pair := range checks {
		if pair[0] != pair[1] {
			t.Errorf("%s = %v, want %v", name, pair[0], pair[1])
		}
	}
}

// Every setting reaches its field.
func TestSettingsAreRead(t *testing.T) {
	c := load(envOf(map[string]string{
		"HOST_VALIDATION_MODE": "warn", "FC_RUN_UID": "-1", "FC_RUN_GID": "7",
		"ROOT_DIRECTORY": "/r", "ASSETS_PATH": " /a ", "FIRECRACKER_BINARY": "/fc", "KERNEL_PATH": "/k",
		"SOCKET_DIR": "/s", "SNAPSHOT_DIR": "/snap", "ACTIVE_DISK_BACKEND": " FileSystem ", "ACTIVE_DISK_DIR": "/d",
		"ACTIVE_DISK_CLONE_MODE": "required",
		"WORKER_JAILER":          "restore-only", "JAILER_PATH": "/j", "JAIL_BASE_DIR": "/jb", "JAIL_ASSETS_DIR": "/ja", "JAIL_UID_BASE": "5000",
		"WORKER_ALLOCATABLE_VCPUS": "96", "WORKER_CPU_OVERCOMMIT_RATIO": "2.5", "WORKER_MAX_SESSIONS": "50", "SLOT_COUNT": "48",
		"MAX_CONCURRENT_PROVISIONS": "6", "WORKER_ALLOCATABLE_MEMORY_MB": "960000", "WORKER_MEMORY_OVERCOMMIT_RATIO": "1.5",
		"WORKER_DISK_CAP_GB": "900", "WORKER_DISK_RESERVE_GB": "50", "WORKER_DISK_OVERCOMMIT_RATIO": "2",
		"WORKER_ID": "aws-worker-1", "WORKER_POOL": "p", "WORKER_ADVERTISE_URL": "http://10.0.2.146:9876", "WORKER_BIND": "0.0.0.0:9876",
		"WORKER_TOKEN": "tok", "ORCHESTRATOR_URL": "http://o:8090", "CONTROL_PLANE_INTERNAL_URL": "http://cp",
		"TEMPLATE_SOURCE": "prebuilt", "DEFAULT_TEMPLATE_RELEASE": "standard-1", "TEMPLATE_CACHE_DIR": "/tc",
		"WORKER_IMAGES": "agents=v1@" + strings.Repeat("a", 64), "WORKER_IMAGES_DIR": "/img", "WORKER_AGENT_SIZES": "8cpu-32gb",
		"BLOB_STORAGE_ACCOUNT": "acct", "BLOB_SECRET_KEY": "key", "BLOB_CONTAINER_NAME": "c",
		"SANDBOX_CHECKPOINTS_ENABLED": "false", "SANDBOX_CHECKPOINT_CONTAINER_NAME": "cc", "SANDBOX_CHECKPOINT_PREFIX": "cp",
		"WORKER_MAX_TERMINALS_PER_SANDBOX": "3", "AGENT_BUSY_GRACE": "0",
		"GIT_PROXY_UPSTREAM": "https://git", "IDE_BINARY": "/ide", "IDE_WORKSPACE": "/w", "IDE_PORT": "4000",
		"WORKER_LOG_INGEST_URL": "http://logs", "WORKER_LOG_SPOOL_DIR": "/spool", "WORKER_PPROF_ADDR": "127.0.0.1:6060",
		"SHUTDOWN_GRACE_PERIOD_SECONDS": "60", "SHUTDOWN_PAUSE_CONCURRENCY": "8",
		"LOG_LEVEL": "debug", "LOG_FORMAT": "text",
	}))
	if len(c.Warnings) != 0 {
		t.Fatalf("warnings for valid values: %v", c.Warnings)
	}
	want := hostPaths{root: "/r", assets: "/a", firecracker: "/fc", kernel: "/k", socketDir: "/s", snapshotDir: "/snap",
		activeDiskBackend: "filesystem", activeDiskDir: "/d", activeDiskCloneMode: "required"}
	if c.paths != want {
		t.Errorf("paths = %+v, want %+v", c.paths, want)
	}
	got := fmt.Sprintf("%v %d %d | %+v | %+v | %+v | %+v | %+v | %+v | %d %v | %+v | %+v | %+v",
		c.HostValidationMode, c.FCRunUID, c.FCRunGID, c.Jail, c.Capacity, c.Identity, c.Images, c.Blob, c.Checkpoints,
		c.Sessions.MaxTerminals, *c.Sessions.AgentBusyGrace, c.Services, c.Shutdown, c.Log)
	for _, part := range []string{
		"warn -1 7",
		"{Mode:restore-only JailerPath:/j BaseDir:/jb AssetsDir:/ja UIDBase:5000}",
		"{AllocatableVCPUs:96 CPUOvercommitRatio:2.5 MaxSessions:50 SlotCount:48 MaxConcurrentProvisions:6 AllocatableMemoryMB:960000 MemoryOvercommitRatio:1.5 DiskCapGB:900 DiskReserveGB:50 DiskOvercommitRatio:2}",
		"{ID:aws-worker-1 Pool:p AdvertiseURL:http://10.0.2.146:9876 Bind:0.0.0.0:9876 Token:tok OrchestratorURL:http://o:8090 ControlPlaneURL:http://cp}",
		"{TemplateSource:prebuilt DefaultRelease:standard-1 TemplateCacheDir:/tc Pinned:agents=v1@" + strings.Repeat("a", 64) + " Dir:/img AgentSizes:8cpu-32gb}",
		"{Account:acct Key:key Container:c}",
		"{Enabled:false Container:cc Prefix:cp}",
		"3 0s",
		"{GitProxyUpstream:https://git IDEBinary:/ide IDEWorkspace:/w IDEPort:4000 LogIngestURL:http://logs LogSpoolDir:/spool PprofAddr:127.0.0.1:6060}",
		"{GracePeriod:1m0s PauseConcurrency:8}",
		"{Debug:true Text:true}",
	} {
		if !strings.Contains(got, part) {
			t.Errorf("settings missing %s\nin %s", part, got)
		}
	}
}

// A value the worker can't use is ignored: the default stays and a warning
// names the setting and the value.
func TestUnusableValuesAreIgnoredWithAWarning(t *testing.T) {
	cases := []struct {
		key, value string
		check      func(*Config) bool
	}{
		{"WORKER_MAX_SESSIONS", "abc", func(c *Config) bool { return c.Capacity.MaxSessions == 200 }},
		{"WORKER_MAX_SESSIONS", "-3", func(c *Config) bool { return c.Capacity.MaxSessions == 200 }},
		{"WORKER_ALLOCATABLE_VCPUS", "0", func(c *Config) bool { return c.Capacity.AllocatableVCPUs == runtime.NumCPU() }},
		{"WORKER_CPU_OVERCOMMIT_RATIO", "0.5", func(c *Config) bool { return c.Capacity.CPUOvercommitRatio == 4 }},
		{"WORKER_MEMORY_OVERCOMMIT_RATIO", "lots", func(c *Config) bool { return c.Capacity.MemoryOvercommitRatio == 1 }},
		{"WORKER_DISK_OVERCOMMIT_RATIO", "NaN", func(c *Config) bool { return c.Capacity.DiskOvercommitRatio == 1 }},
		{"SLOT_COUNT", "-1", func(c *Config) bool { return c.Capacity.SlotCount == 0 }},
		{"JAIL_UID_BASE", "x", func(c *Config) bool { return c.Jail.UIDBase == 100000 }},
		{"FC_RUN_UID", "root", func(c *Config) bool { return c.FCRunUID == 0 }},
		{"IDE_PORT", "70000", func(c *Config) bool { return c.Services.IDEPort == plane.DefaultIDEPort }},
		{"AGENT_BUSY_GRACE", "15", func(c *Config) bool { return c.Sessions.AgentBusyGrace == nil }},
		{"AGENT_BUSY_GRACE", "-1m", func(c *Config) bool { return c.Sessions.AgentBusyGrace == nil }},
		{"SHUTDOWN_GRACE_PERIOD_SECONDS", "5m", func(c *Config) bool { return c.Shutdown.GracePeriod == 300*time.Second }},
		{"TEMPLATE_SOURCE", "Prebuilt", func(c *Config) bool { return c.Images.TemplateSource == "build" }},
		{"HOST_VALIDATION_MODE", "relaxed", func(c *Config) bool { return c.HostValidationMode == "strict" }},
		{"LOG_LEVEL", "DEBUG", func(c *Config) bool { return !c.Log.Debug }},
		{"LOG_FORMAT", "pretty", func(c *Config) bool { return !c.Log.Text }},
		{"SANDBOX_CHECKPOINTS_ENABLED", "no", func(c *Config) bool { return c.Checkpoints.Enabled }},
	}
	for _, tc := range cases {
		c := load(envOf(map[string]string{tc.key: tc.value}))
		if !tc.check(c) {
			t.Errorf("%s=%q: the default was not kept", tc.key, tc.value)
		}
		if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], tc.key+"=") || !strings.Contains(c.Warnings[0], tc.value) {
			t.Errorf("%s=%q: warnings = %v", tc.key, tc.value, c.Warnings)
		}
	}
}

// Setting an optional cap to its default (0) restates it and is not a mistake.
func TestRestatingTheDefaultIsNotAWarning(t *testing.T) {
	c := load(envOf(map[string]string{"WORKER_DISK_CAP_GB": "0", "SLOT_COUNT": "0", "WORKER_ALLOCATABLE_MEMORY_MB": "0", "TEMPLATE_SOURCE": "build"}))
	if len(c.Warnings) != 0 {
		t.Fatalf("warnings: %v", c.Warnings)
	}
}

// Numbers may carry stray spaces (and a sign, as before); identities, URLs and
// tokens are used exactly as set.
func TestOnlyNumbersAndNamesAreTrimmed(t *testing.T) {
	c := load(envOf(map[string]string{
		"WORKER_MAX_SESSIONS": " 50 ", "IDE_PORT": "+4000",
		"WORKER_TOKEN": "tok ", "WORKER_ID": " w1", "WORKER_POOL": "p ", "WORKER_BIND": " :9876",
		"WORKER_ADVERTISE_URL": "http://w ", "ORCHESTRATOR_URL": " http://o", "CONTROL_PLANE_INTERNAL_URL": "http://cp ",
	}))
	if len(c.Warnings) != 0 || c.Capacity.MaxSessions != 50 || c.Services.IDEPort != 4000 {
		t.Fatalf("sessions %d, ide port %d, warnings %v", c.Capacity.MaxSessions, c.Services.IDEPort, c.Warnings)
	}
	want := Identity{ID: " w1", Pool: "p ", AdvertiseURL: "http://w ", Bind: " :9876", Token: "tok ",
		OrchestratorURL: " http://o", ControlPlaneURL: "http://cp "}
	if c.Identity != want {
		t.Fatalf("identity = %+v, want %+v", c.Identity, want)
	}
}

// Checkpoints go to the Blob container unless they have their own.
func TestCheckpointContainerDefaultsToTheBlobContainer(t *testing.T) {
	c := load(envOf(map[string]string{"BLOB_CONTAINER_NAME": "renderops"}))
	if c.Checkpoints.Container != "renderops" {
		t.Fatalf("checkpoint container = %q", c.Checkpoints.Container)
	}
}

// The startup log shows whether secrets are set, never their values.
func TestLogAttrsHideSecrets(t *testing.T) {
	c := load(envOf(map[string]string{"WORKER_TOKEN": "worker-secret-value", "BLOB_SECRET_KEY": "blob-secret-value", "WORKER_ID": "w1"}))
	logged := fmt.Sprint(c.LogAttrs()...)
	if strings.Contains(logged, "secret-value") || !strings.Contains(logged, "w1") {
		t.Fatalf("logged settings: %s", logged)
	}
}

// An agents build doesn't also build (and activate) the standard release or
// the micro benchmark unless asked to.
func TestBuilderDefaultsFollowBuildAgents(t *testing.T) {
	b, warnings := loadBuilder(envOf(map[string]string{"BUILD_AGENTS": "true"}))
	if !b.BuildAgents || b.BuildStandard || b.BuildMicro || b.Store != "blob" || len(warnings) != 0 {
		t.Fatalf("builder = %+v, warnings %v", b, warnings)
	}
	b, warnings = loadBuilder(envOf(map[string]string{"BUILD_MICRO": "maybe", "TEMPLATE_STORE": "local",
		"TEMPLATE_BUILD_DIR": "/b", "TEMPLATE_STORE_DIR": "/s", "STANDARD_PROVISION": "pip install numpy"}))
	if b.BuildAgents || !b.BuildStandard || !b.BuildMicro || b.Store != "local" || len(warnings) != 1 ||
		b.BuildDir != "/b" || b.StoreDir != "/s" || b.StandardProvision != "pip install numpy" {
		t.Fatalf("builder = %+v, warnings %v", b, warnings)
	}
}
