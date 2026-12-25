// Control plane: auth, billing, metering ingestion, and the public REST API.
// Lifecycle commands delegate to the orchestrator; execution is sent directly
// to the selected private worker. This process never owns a local VM.
package main

import (
	"context"
	"encoding/json"
	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/controlplane"
	controlconfig "github.com/renderops-ai/renderops-sandbox/control-plane/internal/controlplane/config"
	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/handler"
	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/ideauth"
	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/middleware"
	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/modelrelay"
	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/preview"
	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/secrets"
	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/uploads"
	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/wake"
	"github.com/renderops-ai/renderops-sandbox/db/platform"
	"github.com/renderops-ai/renderops-sandbox/shared/agent"
	"github.com/renderops-ai/renderops-sandbox/shared/logstream"
	"github.com/renderops-ai/renderops-sandbox/shared/metering"
	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	"github.com/renderops-ai/renderops-sandbox/shared/terminal"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

func setupLogger() {
	level := slog.LevelInfo
	if os.Getenv("LOG_LEVEL") == "debug" {
		level = slog.LevelDebug
	}
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler
	if os.Getenv("LOG_FORMAT") == "text" {
		h = slog.NewTextHandler(os.Stdout, opts)
	} else {
		h = slog.NewJSONHandler(os.Stdout, opts)
	}
	slog.SetDefault(slog.New(h))
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"status":  "ok",
		"message": "control plane is healthy",
		"role":    "control-plane",
	})
}

func main() {
	setupLogger()

	cfg, err := controlconfig.Load()
	if err != nil {
		slog.Error("startup validation failed", "err", err)
		os.Exit(1)
	}

	platformClient, err := platform.NewClient(context.Background(), cfg.DatabaseURL)
	if err != nil {
		slog.Error("postgres initialization failed", "err", err)
		os.Exit(1)
	}
	defer platformClient.Close()
	retentionCtx, stopRetention := context.WithCancel(context.Background())
	defer stopRetention()
	go platformClient.RunLogRetention(retentionCtx)
	// The admin page's tables: security_events 90 days, metric_counters 30,
	// api_key_ips unseen for 90.
	go platformClient.RunObservabilityRetention(retentionCtx)
	// The sandboxes page's hourly activity, from audit events (one control
	// plane rolls at a time).
	go platformClient.RunActivityRollup(retentionCtx)
	// Per-minute counters for the admin page (metric_counters).
	counters := platform.NewCounters(platformClient)
	go counters.Run(retentionCtx)

	executionPolicy, err := platformClient.LoadExecutionPolicy(context.Background())
	if err != nil {
		slog.Error("execution policy load failed", "err", err)
		os.Exit(1)
	}
	billingConfig, err := platformClient.LoadBillingConfig(context.Background())
	if err != nil {
		slog.Error("billing config load failed", "err", err)
		os.Exit(1)
	}

	orchestratorClient := orchestrator.NewClient(cfg.OrchestratorURL, cfg.OrchestratorToken)
	defer func() {
		if err := orchestratorClient.Close(); err != nil {
			slog.Warn("close orchestrator connections failed", "err", err)
		}
	}()
	healthCtx, healthCancel := context.WithTimeout(context.Background(), 10*time.Second)
	err = orchestratorClient.Health(healthCtx)
	healthCancel()
	if err != nil {
		slog.Warn("orchestrator not healthy at startup; lifecycle requests will fail until it is", "url", cfg.OrchestratorURL, "err", err)
	} else {
		slog.Info("orchestrator reachable", "url", cfg.OrchestratorURL)
	}

	// One connection per worker, shared by every call the control plane makes
	// to workers: commands, terminals, IDEs, model access and agent sessions.
	workers := agent.NewPool(cfg.WorkerToken)
	defer func() {
		if err := workers.Close(); err != nil {
			slog.Warn("close worker connections failed", "err", err)
		}
	}()
	// Workers stop themselves when idle; with WAKE_WORKER_INSTANCE_IDS set, a
	// create or resume that finds no capacity starts the stopped ones.
	var lifecycle controlplane.Orchestrator = orchestratorClient
	if cfg.Wake.Enabled() {
		waker, err := wake.Connect(context.Background(), cfg.Wake.Region, cfg.Wake.WorkerInstanceIDs)
		if err != nil {
			slog.Error("starting stopped workers on demand is configured but unusable", "component", "wake", "err", err)
			os.Exit(1)
		}
		lifecycle = wake.WakingOrchestrator(orchestratorClient, waker)
		slog.Info("stopped workers start on demand", "component", "wake",
			"instances", cfg.Wake.WorkerInstanceIDs, "region", cfg.Wake.Region)
	}
	svc := controlplane.NewService(platformClient, lifecycle, func(endpoint string) controlplane.Worker {
		return workers.Worker(endpoint)
	})
	terminalWorkers := agent.NewTerminalPool(workers)
	terminalManager, err := terminal.NewManager(terminal.DeriveSigningSecret(cfg.WorkerToken), 60*time.Second)
	if err != nil {
		slog.Error("terminal token initialization failed", "err", err)
		os.Exit(1)
	}
	previewSigner, err := preview.NewSigner(preview.DeriveSigningSecret(cfg.WorkerToken))
	if err != nil {
		slog.Error("preview token initialization failed", "err", err)
		os.Exit(1)
	}
	ideSigner, err := ideauth.NewSigner(ideauth.DeriveSigningSecret(cfg.WorkerToken))
	if err != nil {
		slog.Error("IDE token initialization failed", "err", err)
		os.Exit(1)
	}
	ideWorkers := agent.NewIDEClient(workers)
	// Pauses the running sandboxes of accounts whose balance reached $0.
	go svc.RunCreditSweep(retentionCtx, 30*time.Second)

	// Model access: sandboxes call their agent's model through the worker's model
	// proxy and this relay, which adds the owner's saved provider key.
	var secretsKey []byte
	if cfg.SecretsEncryptionKey != "" {
		if secretsKey, err = secrets.ParseKey(cfg.SecretsEncryptionKey); err != nil {
			slog.Error("invalid SECRETS_ENCRYPTION_KEY", "err", err)
			os.Exit(1)
		}
	} else {
		slog.Warn("SECRETS_ENCRYPTION_KEY not set; model access for agent sessions is disabled")
	}
	modelWorkers := agent.NewModelAccessClient(workers)

	// Agent sessions: claim sessions from the platform's queue and run each
	// one's Claude Code turns in its sandbox (off unless AGENT_RUNNER_ENABLED).
	runnerCtx, stopRunner := context.WithCancel(context.Background())
	defer stopRunner()
	runnerDone := make(chan struct{})
	if cfg.AgentRunner.Enabled {
		pool := newAgentPool(cfg, svc, orchestratorClient, workers, modelWorkers, platformClient, secretsKey, billingConfig.Model)
		go func() {
			defer close(runnerDone)
			pool.Run(runnerCtx)
		}()
	} else {
		close(runnerDone)
		slog.Info("agent session runner disabled (AGENT_RUNNER_ENABLED is not true)")
	}

	// CLI folder uploads: clients PUT archives to S3 (UPLOADS_S3_BUCKET) or
	// Azure Blob (UPLOADS_CONTAINER_NAME) through short-lived signed URLs;
	// off unless one is set.
	var uploadStore handler.UploadStore
	uploadsCtx, stopUploads := context.WithCancel(context.Background())
	defer stopUploads()
	if cfg.Uploads.Enabled() {
		var blobs uploads.Blobs
		var err error
		if cfg.Uploads.S3Bucket != "" {
			blobs, err = uploads.NewS3Blobs(uploadsCtx, cfg.Uploads.S3Region, cfg.Uploads.S3Bucket)
		} else {
			blobs, err = uploads.NewAzureBlobs(cfg.Uploads.Account, cfg.Uploads.AccountKey, cfg.Uploads.Container)
		}
		if err != nil {
			slog.Error("upload storage initialization failed", "err", err)
			os.Exit(1)
		}
		store := uploads.New(blobs, cfg.Uploads.MaxBytes, slog.With("component", "uploads"))
		go store.Run(uploadsCtx)
		uploadStore = store
		slog.Info("uploads enabled", "s3_bucket", cfg.Uploads.S3Bucket, "container", cfg.Uploads.Container,
			"max_bytes", cfg.Uploads.MaxBytes)
	} else {
		slog.Info("uploads disabled (neither UPLOADS_S3_BUCKET nor UPLOADS_CONTAINER_NAME is set)")
	}

	publicMux := http.NewServeMux()
	handler.RecordTerminalDropsTo(platformClient)
	publicMux.HandleFunc("/session", handler.SessionHandler(svc, platformClient))
	publicMux.HandleFunc("/session/", handler.SessionHandler(svc, platformClient))
	publicMux.HandleFunc("GET /v1/catalog", handler.CatalogHandler())
	publicMux.HandleFunc("POST /v1/sandboxes/{sandboxID}/terminals", handler.CreateTerminalHandler(svc, orchestratorClient, terminalWorkers, terminalManager))
	publicMux.HandleFunc("POST /v1/sandboxes/{sandboxID}/ports/{port}/preview", handler.CreatePreviewHandler(svc, previewSigner, cfg.PreviewDomain))
	publicMux.HandleFunc("POST /v1/sandboxes/{sandboxID}/ide/sessions", handler.CreateIDESessionHandler(svc, orchestratorClient, ideWorkers, ideSigner, cfg.PreviewDomain))
	publicMux.HandleFunc("POST /v1/sandboxes/{sandboxID}/model-access", handler.CreateModelAccessHandler(svc, orchestratorClient, modelWorkers, platformClient, secretsKey, svc))
	publicMux.HandleFunc("DELETE /v1/sandboxes/{sandboxID}/model-access", handler.DeleteModelAccessHandler(svc, orchestratorClient, modelWorkers))
	publicMux.HandleFunc("GET /v1/model-access", handler.ListModelAccessHandler(platformClient, secretsKey))
	// Files API for the dashboard's Code tab: guest scripts through the
	// worker's exec, never resuming a paused sandbox.
	publicMux.HandleFunc("GET /v1/sandboxes/{sandboxID}/files/tree", handler.FileTreeHandler(svc, svc))
	publicMux.HandleFunc("GET /v1/sandboxes/{sandboxID}/files/content", handler.ReadFileHandler(svc, svc))
	publicMux.HandleFunc("PUT /v1/sandboxes/{sandboxID}/files/content", handler.WriteFileHandler(svc, svc))
	publicMux.HandleFunc("GET /v1/sandboxes/{sandboxID}/files/changes", handler.FileChangesHandler(svc, svc))
	publicMux.HandleFunc("GET /v1/sandboxes/{sandboxID}/files/patch", handler.FilePatchHandler(svc, svc))
	// What the sandbox's agent is doing (its hooks' state file), polled by the
	// dashboard: a passive read that never resumes or wakes the sandbox.
	publicMux.HandleFunc("GET /v1/sandboxes/{sandboxID}/agent-state", handler.AgentStateHandler(svc, svc))
	// CLI uploads: a write URL for an archive, then extract it in the sandbox.
	publicMux.HandleFunc("POST /v1/sandboxes/{sandboxID}/uploads", handler.CreateUploadHandler(svc, svc, uploadStore))
	publicMux.HandleFunc("POST /v1/sandboxes/{sandboxID}/uploads/{uploadID}/extract", handler.ExtractUploadHandler(svc, svc, uploadStore))

	rootMux := http.NewServeMux()
	rootMux.HandleFunc("/health", healthHandler)
	rootMux.Handle(metering.Route, metering.Handler(platformClient, cfg.WorkerToken))
	rootMux.Handle(logstream.Route, logstream.Handler(platformClient, cfg.WorkerToken))
	if len(secretsKey) > 0 {
		relay := modelrelay.New(platformClient, secretsKey, cfg.WorkerToken)
		relay.CountRequests(func(userID string, status int, took time.Duration) {
			counters.Add("model_relay", userID+"|"+strconv.Itoa(status), took)
		})
		rootMux.Handle(plane.RouteModelRelay, relay)
	}
	rootMux.HandleFunc("GET /v1/terminals/{terminalID}", handler.AttachTerminalHandler(orchestratorClient, terminalWorkers, terminalManager, cfg.TerminalAllowedOrigins))
	rootMux.Handle("/", middleware.Auth(platformClient, executionPolicy, billingConfig)(publicMux))

	port := ":" + cfg.Port
	slog.Info("control plane is running", "port", port)

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	chain := middleware.Logging(rootMux)

	srv := &http.Server{
		Addr:              port,
		Handler:           chain,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20, // 1MB
	}

	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("error serving API", "err", err)
			os.Exit(1)
		}
	}()

	<-quit
	slog.Info("shutting down control plane")
	// Stop claiming agent sessions and stop their heartbeats. Running guest
	// turns are left alone: their leases expire and the next runner continues.
	stopRunner()
	select {
	case <-runnerDone:
	case <-time.After(10 * time.Second):
		slog.Warn("agent session runner did not stop in time")
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Warn("http server shutdown error", "err", err)
	}
	slog.Info("shutdown complete")
}
