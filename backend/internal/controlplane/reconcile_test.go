package controlplane

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"backend/internal/orchestrator"
	"backend/internal/plane"
)

// A worker that no longer has the sandbox (it restarted without it) makes the
// control plane retire the row. A lost VM, or any other failure, does not,
// even one whose message says "not found".
func TestReconcileRetiresOnlySandboxesTheWorkerDoesNotHave(t *testing.T) {
	var mu sync.Mutex
	var destroyed []string
	orch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			destroyed = append(destroyed, r.URL.Path)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer orch.Close()
	svc := &Service{orchestrator: orchestrator.NewClient(orch.URL, "secret")}

	for name, test := range map[string]struct {
		workerErr   error
		wantDestroy bool
	}{
		"worker does not have it": {workerErr: fmt.Errorf("%w: session sandbox-1 not found", plane.ErrSandboxNotFound), wantDestroy: true},
		"VM lost":                 {workerErr: &plane.LostError{Reason: "VM crashed (out of memory)"}},
		"other failure":           {workerErr: errors.New("agent Internal: hydrate checkpoint: template: not found")},
	} {
		mu.Lock()
		destroyed = nil
		mu.Unlock()

		err := svc.reconcile(context.Background(), "sandbox-1", test.workerErr)
		if err == nil {
			t.Fatalf("%s: reconcile returned nil", name)
		}
		mu.Lock()
		gotDestroy := len(destroyed) == 1 && destroyed[0] == "/internal/sandboxes/sandbox-1"
		mu.Unlock()
		if gotDestroy != test.wantDestroy {
			t.Fatalf("%s: destroyed %v, want destroy %v", name, destroyed, test.wantDestroy)
		}
		if !test.wantDestroy && !errors.Is(err, test.workerErr) && err.Error() != test.workerErr.Error() {
			t.Fatalf("%s: error = %v, want the worker's", name, err)
		}
	}
}
