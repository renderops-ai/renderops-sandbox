package controlplane

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// A worker that no longer has the sandbox (it restarted without it) makes the
// control plane retire the row. A lost VM, or any other failure, does not,
// even one whose message says "not found".
func TestReconcileRetiresOnlySandboxesTheWorkerDoesNotHave(t *testing.T) {
	for name, test := range map[string]struct {
		workerErr   error
		wantDestroy bool
	}{
		"worker does not have it": {workerErr: fmt.Errorf("%w: session sandbox-1 not found", plane.ErrSandboxNotFound), wantDestroy: true},
		"VM lost":                 {workerErr: &plane.LostError{Reason: "VM crashed (out of memory)"}},
		"other failure":           {workerErr: errors.New("agent Internal: hydrate checkpoint: template: not found")},
	} {
		orch := &fakeOrchestrator{}
		svc := &Service{orchestrator: orch}

		err := svc.reconcile(context.Background(), "sandbox-1", test.workerErr)
		if err == nil {
			t.Fatalf("%s: reconcile returned nil", name)
		}
		if destroyed := slices.Contains(orch.calls, "destroy sandbox-1"); destroyed != test.wantDestroy {
			t.Fatalf("%s: orchestrator calls %v, want destroy %v", name, orch.calls, test.wantDestroy)
		}
		if !test.wantDestroy && !errors.Is(err, test.workerErr) && err.Error() != test.workerErr.Error() {
			t.Fatalf("%s: error = %v, want the worker's", name, err)
		}
	}
}
