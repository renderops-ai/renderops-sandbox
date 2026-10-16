package orchestrator

import (
	"backend/internal/exitreason"
	"bytes"
	"context"
	"io"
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

func TestWorkerExitCauseReachesStore(t *testing.T) {
	for _, reason := range []string{exitreason.MaxLifetime, exitreason.PausedExpired, exitreason.Unknown} {
		store := &exitStore{}
		server := NewHTTPServer(NewService(store, time.Minute), "control-secret", "worker-secret")
		req := httptest.NewRequest(http.MethodPost, "/internal/workers/worker-1/sandboxes/sandbox-1/state", bytes.NewBufferString(`{"state":"destroyed"}`))
		req.Header.Set(AuthHeader, "worker-secret")
		req.Header.Set(exitreason.Header, reason)
		res := httptest.NewRecorder()
		server.Handler().ServeHTTP(res, req)
		if res.Code != http.StatusNoContent || store.reason != reason {
			t.Fatalf("status=%d reason=%s body=%s", res.Code, store.reason, res.Body.String())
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

func TestClientTransmitsExitCause(t *testing.T) {
	client := NewClient("http://internal", "secret")
	client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get(exitreason.Header) != exitreason.Deleted {
			t.Error("client lost trusted cause")
		}
		return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(bytes.NewReader(nil)), Header: make(http.Header)}, nil
	})
	if err := client.Destroy(exitreason.With(context.Background(), exitreason.Deleted), "sandbox-1"); err != nil {
		t.Fatal(err)
	}
}
