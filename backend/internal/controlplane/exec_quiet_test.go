package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"backend/internal/orchestrator"
	"backend/internal/plane"
)

// recordingWorker records each exec and fails it, so no Service method goes
// on to the database (the Service has none here).
type recordingWorker struct {
	mu  sync.Mutex
	got []plane.ExecRequest
}

func (w *recordingWorker) Run(context.Context, string, plane.RunRequest) (plane.ExecResult, error) {
	return plane.ExecResult{}, errors.New("guest unavailable")
}

func (w *recordingWorker) Exec(_ context.Context, _ string, req plane.ExecRequest) (plane.ExecResult, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.got = append(w.got, req)
	return plane.ExecResult{}, errors.New("guest unavailable")
}

// The Service's exec methods send their options to the worker the sandbox is
// placed on.
func TestServiceSendsExecOptionsToTheWorker(t *testing.T) {
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/internal/placements/sandbox-1" {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(orchestrator.Placement{
			SandboxID: "sandbox-1", WorkerID: "worker-1", Endpoint: "http://worker-1:9876", State: "active",
		}); err != nil {
			t.Errorf("encode placement: %v", err)
		}
	}))
	defer orch.Close()
	worker := &recordingWorker{}
	var endpoints []string
	svc := &Service{orchestrator: orchestrator.NewClient(orch.URL, "secret"), workers: func(endpoint string) Worker {
		endpoints = append(endpoints, endpoint)
		return worker
	}}
	ctx := context.Background()

	if _, err := svc.Exec(ctx, "sandbox-1", "ls", 5); err == nil {
		t.Fatal("Exec: want the worker's error")
	}
	if _, err := svc.ExecQuiet(ctx, "sandbox-1", "cat notes.txt", 5); err == nil {
		t.Fatal("ExecQuiet: want the worker's error")
	}
	if _, err := svc.ExecIfActive(ctx, "sandbox-1", "cat notes.txt", 5, plane.ExecOptions{Passive: true, Quiet: true}); err == nil {
		t.Fatal("ExecIfActive: want the worker's error")
	}

	want := []plane.ExecRequest{
		{Command: "ls", TimeoutS: 5},
		{Command: "cat notes.txt", TimeoutS: 5, Quiet: true},
		{Command: "cat notes.txt", TimeoutS: 5, ActiveOnly: true, Passive: true, Quiet: true},
	}
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if len(worker.got) != len(want) {
		t.Fatalf("worker got %+v, want %+v", worker.got, want)
	}
	for i := range want {
		if worker.got[i] != want[i] {
			t.Fatalf("request %d = %+v, want %+v", i, worker.got[i], want[i])
		}
	}
	for _, endpoint := range endpoints {
		if endpoint != "http://worker-1:9876" {
			t.Fatalf("reached worker %q, want the placement's", endpoint)
		}
	}
}
