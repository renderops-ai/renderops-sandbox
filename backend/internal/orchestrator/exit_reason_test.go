package orchestrator

import (
	"backend/internal/exitreason"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type exitStore struct {
	fakeStore
	reason string
}

func (s *exitStore) ReleaseWorkerPlacement(ctx context.Context, id, worker, state string) error {
	s.reason = exitreason.From(ctx)
	return s.fakeStore.ReleaseWorkerPlacement(ctx, id, worker, state)
}

// A worker's report of why a sandbox ended reaches the store, over the client
// workers use.
func TestWorkerExitCauseReachesStore(t *testing.T) {
	for _, reason := range []string{exitreason.MaxLifetime, exitreason.PausedExpired, exitreason.Unknown} {
		store := &exitStore{}
		url, _ := startOrchestrator(t, NewService(store, time.Minute))
		client := newTestClient(t, url, testWorkerToken)
		if err := client.ReportWorkerState(exitreason.With(context.Background(), reason), "worker-1", "sandbox-1", "destroyed"); err != nil {
			t.Fatal(err)
		}
		if store.reason != reason {
			t.Fatalf("store got exit reason %q, want %q", store.reason, reason)
		}
	}
}

func TestInvalidInternalExitCauseRejected(t *testing.T) {
	server := NewHTTPServer(NewService(&fakeStore{}, time.Minute), "control-secret", "worker-secret")
	req := httptest.NewRequest(http.MethodPost, "/internal/workers/worker-1/sandboxes/sandbox-1/state", bytes.NewBufferString(`{"state":"destroyed"}`))
	req.Header.Set(AuthHeader, "worker-secret")
	req.Header.Set(exitreason.Header, "guessed-oom")
	res := httptest.NewRecorder()
	server.Handler().ServeHTTP(res, req)
	if res.Code != http.StatusBadRequest {
		t.Fatal(res.Code)
	}
}
