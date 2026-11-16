package orchestrator

import (
	"errors"
	"testing"

	orchestratorv1 "github.com/renderops-ai/renderops-sandbox/shared/rpc/orchestrator/v1"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The orchestrator's typed reasons come back as the errors callers act on.
func TestClientErrorMapsTheRunningLimit(t *testing.T) {
	st, err := status.New(codes.ResourceExhausted, "running sandbox limit reached: 10 running, the limit is 10").
		WithDetails(&orchestratorv1.OrchestratorError{Reason: orchestratorv1.OrchestratorErrorReason_ORCHESTRATOR_ERROR_REASON_SANDBOX_LIMIT})
	if err != nil {
		t.Fatal(err)
	}
	got := clientError(st.Err())
	if !errors.Is(got, ErrSandboxLimit) {
		t.Fatalf("clientError = %v, want ErrSandboxLimit", got)
	}
	if errors.Is(got, ErrNoCapacity) {
		t.Fatalf("the limit must not read as no capacity (callers retry that): %v", got)
	}
}
