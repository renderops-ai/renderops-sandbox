// Orchestrator owns worker registration, health, capacity reservations, and
// durable sandbox placement. It is an internal service and is never exposed to
// end users or placed in the execution streaming path.
package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/renderops-ai/renderops-sandbox/db/platform"
	orchestratorconfig "github.com/renderops-ai/renderops-sandbox/orchestrator/internal/config"
	orchestratorservice "github.com/renderops-ai/renderops-sandbox/orchestrator/internal/service"
	"github.com/renderops-ai/renderops-sandbox/shared/agent"
	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/rpc"

	"github.com/soheilhy/cmux"
)

// The database layer is the orchestrator's store.
var _ orchestratorservice.Store = (*platform.Client)(nil)

const (
	staleSchedulingThreshold = 5 * time.Minute
	staleSchedulingInterval  = time.Minute
	// A destroy that failed partway is retried once its row has been
	// "destroying" longer than any destroy may run (two minutes). A pass
	// starts no new destroy after its timeout.
	stuckDestroyAge         = 3 * time.Minute
	stuckDestroyInterval    = time.Minute
	stuckDestroyPassTimeout = 50 * time.Second
)

func main() {
	cfg, err := orchestratorconfig.Load()
	if err != nil {
		slog.Error("orchestrator startup validation failed", "err", err)
		os.Exit(1)
	}

	db, err := platform.NewClient(context.Background(), cfg.DatabaseURL)
	if err != nil {
		slog.Error("orchestrator postgres initialization failed", "err", err)
		os.Exit(1)
	}
	defer db.Close()

	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if count, err := db.FailStaleUnplacedSandboxes(cleanupCtx, staleSchedulingThreshold); err != nil {
		slog.Warn("initial stale scheduling cleanup failed", "err", err)
	} else if count > 0 {
		slog.Info("marked stale unplaced sandboxes as error", "count", count)
	}
	cleanupCancel()

	workers := agent.NewPool(cfg.WorkerToken)
	defer func() {
		if err := workers.Close(); err != nil {
			slog.Warn("close worker connections failed", "err", err)
		}
	}()
	service := orchestratorservice.NewService(
		db,
		cfg.HeartbeatTTL,
		orchestratorservice.WithPlacementPolicy(orchestrator.PlacementPolicy{
			CPUOvercommitRatio:    cfg.CPUOvercommitRatio,
			MemoryOvercommitRatio: cfg.MemoryOvercommitRatio,
		}),
		orchestratorservice.WithWorkerClientFactory(func(endpoint string) orchestratorservice.WorkerClient {
			return workers.Worker(endpoint)
		}),
	)
	server := &http.Server{
		Handler:           orchestratorservice.HealthHandler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	// gRPC (the API) and HTTP (the health check) share the port.
	listener, err := net.Listen("tcp", ":"+cfg.Port)
	if err != nil {
		slog.Error("orchestrator listen failed", "port", cfg.Port, "err", err)
		os.Exit(1)
	}
	multiplexer := cmux.New(listener)
	grpcListener := multiplexer.MatchWithWriters(cmux.HTTP2MatchHeaderFieldSendSettings("content-type", "application/grpc"))
	httpListener := multiplexer.Match(cmux.Any())
	grpcServer := orchestratorservice.NewGRPCServer(service, cfg.Token, cfg.WorkerToken)

	slog.Info(
		"orchestrator listening",
		"port", cfg.Port,
		"cpu_overcommit_ratio", cfg.CPUOvercommitRatio,
		"memory_overcommit_ratio", cfg.MemoryOvercommitRatio,
	)
	go func() {
		if err := grpcServer.Serve(grpcListener); err != nil && !rpc.ListenerClosed(err) {
			slog.Error("orchestrator gRPC server failed", "err", err)
		}
	}()
	go func() {
		if err := server.Serve(httpListener); err != nil && err != http.ErrServerClosed && !rpc.ListenerClosed(err) {
			slog.Error("orchestrator HTTP server failed", "err", err)
		}
	}()
	go func() {
		if err := multiplexer.Serve(); err != nil && !rpc.ListenerClosed(err) {
			slog.Error("orchestrator listener failed", "err", err)
			os.Exit(1)
		}
	}()

	cleanupStop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(staleSchedulingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				count, err := db.FailStaleUnplacedSandboxes(ctx, staleSchedulingThreshold)
				cancel()
				if err != nil {
					slog.Warn("stale scheduling cleanup failed", "err", err)
				} else if count > 0 {
					slog.Info("marked stale unplaced sandboxes as error", "count", count)
				}
			case <-cleanupStop:
				return
			}
		}
	}()
	// Its own loop: a pass waits on workers and must not hold up the cleanup
	// above.
	go func() {
		ticker := time.NewTicker(stuckDestroyInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), stuckDestroyPassTimeout)
				finished, err := service.RetryStuckDestroys(ctx, stuckDestroyAge)
				cancel()
				if err != nil {
					slog.Warn("stuck destroy retry failed", "err", err)
				} else if finished > 0 {
					slog.Info("finished stuck destroys", "count", finished)
				}
			case <-cleanupStop:
				return
			}
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	close(cleanupStop)

	// Both servers stop taking calls at once, and the calls in flight share
	// 10 s to finish.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	grpcStopped := make(chan struct{})
	go func() {
		grpcServer.GracefulStop()
		close(grpcStopped)
	}()
	if err := server.Shutdown(ctx); err != nil {
		slog.Warn("orchestrator shutdown failed", "err", err)
	}
	select {
	case <-grpcStopped:
	case <-ctx.Done():
		grpcServer.Stop()
		<-grpcStopped
	}
}
