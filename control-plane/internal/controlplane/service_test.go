package controlplane

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
)

type fakeOrchestrator struct {
	placement    orchestrator.Placement
	placementErr error
	resumeErr    error
	calls        []string
	// afterResume is the placement once a resume succeeds (default: the
	// same worker, active).
	afterResume *orchestrator.Placement
}

func (f *fakeOrchestrator) Placement(_ context.Context, sandboxID string) (orchestrator.Placement, error) {
	f.calls = append(f.calls, "placement "+sandboxID)
	return f.placement, f.placementErr
}

func (f *fakeOrchestrator) Resume(_ context.Context, sandboxID string) error {
	f.calls = append(f.calls, "resume "+sandboxID)
	if f.resumeErr == nil {
		if f.afterResume != nil {
			f.placement = *f.afterResume
		} else {
			f.placement.State = "active"
		}
	}
	return f.resumeErr
}

func (f *fakeOrchestrator) Provision(_ context.Context, request orchestrator.ProvisionRequest) (orchestrator.Placement, error) {
	f.calls = append(f.calls, "provision "+request.SandboxID)
	return f.placement, nil
}

func (f *fakeOrchestrator) Pause(_ context.Context, sandboxID string) error {
	f.calls = append(f.calls, "pause "+sandboxID)
	return nil
}

func (f *fakeOrchestrator) Destroy(_ context.Context, sandboxID string) error {
	f.calls = append(f.calls, "destroy "+sandboxID)
	return nil
}

func TestActivePlacementResumesPausedSandbox(t *testing.T) {
	orch := &fakeOrchestrator{placement: orchestrator.Placement{
		SandboxID: "sandbox-1", WorkerID: "worker-1", Endpoint: "http://worker-1:19876", State: "paused",
	}}

	placement, err := activePlacement(context.Background(), orch, "sandbox-1")
	if err != nil {
		t.Fatalf("activePlacement: %v", err)
	}
	if got, want := strings.Join(orch.calls, ", "), "placement sandbox-1, resume sandbox-1, placement sandbox-1"; got != want {
		t.Fatalf("calls = %q, want %q", got, want)
	}
	if placement.Endpoint != "http://worker-1:19876" || placement.State != "active" {
		t.Fatalf("placement = %+v", placement)
	}
}

// A sandbox whose worker was unavailable resumes on another one: the command
// must go there, not to the worker it was paused on.
func TestActivePlacementFollowsASandboxThatMoved(t *testing.T) {
	orch := &fakeOrchestrator{
		placement: orchestrator.Placement{SandboxID: "sandbox-1", WorkerID: "worker-1", Endpoint: "http://worker-1:19876", State: "paused"},
		afterResume: &orchestrator.Placement{
			SandboxID: "sandbox-1", WorkerID: "worker-2", Endpoint: "http://worker-2:19876", State: "active",
		},
	}

	placement, err := activePlacement(context.Background(), orch, "sandbox-1")
	if err != nil {
		t.Fatalf("activePlacement: %v", err)
	}
	if placement.WorkerID != "worker-2" || placement.Endpoint != "http://worker-2:19876" {
		t.Fatalf("placement = %+v, want worker-2", placement)
	}
}

func TestActivePlacementDoesNotResumeActiveSandbox(t *testing.T) {
	orch := &fakeOrchestrator{placement: orchestrator.Placement{
		SandboxID: "sandbox-1", WorkerID: "worker-1", Endpoint: "http://worker-1:19876", State: "active",
	}}

	if _, err := activePlacement(context.Background(), orch, "sandbox-1"); err != nil {
		t.Fatalf("activePlacement: %v", err)
	}
	if got, want := strings.Join(orch.calls, ", "), "placement sandbox-1"; got != want {
		t.Fatalf("calls = %q, want %q", got, want)
	}
}

// A failed resume must stop the command from reaching the worker, which would
// otherwise restore the VM on its own.
func TestActivePlacementReturnsResumeFailure(t *testing.T) {
	orch := &fakeOrchestrator{
		placement: orchestrator.Placement{SandboxID: "sandbox-1", Endpoint: "http://worker-1:19876", State: "paused"},
		resumeErr: fmt.Errorf("%w: worker full", orchestrator.ErrNoCapacity),
	}

	placement, err := activePlacement(context.Background(), orch, "sandbox-1")
	if !errors.Is(err, orchestrator.ErrNoCapacity) {
		t.Fatalf("error = %v, want ErrNoCapacity", err)
	}
	if placement.Endpoint != "" {
		t.Fatalf("placement = %+v, want none", placement)
	}
}

func TestActivePlacementReturnsPlacementFailure(t *testing.T) {
	orch := &fakeOrchestrator{placementErr: orchestrator.ErrSandboxNotFound}

	if _, err := activePlacement(context.Background(), orch, "sandbox-1"); !errors.Is(err, orchestrator.ErrSandboxNotFound) {
		t.Fatalf("error = %v, want ErrSandboxNotFound", err)
	}
	if got, want := strings.Join(orch.calls, ", "), "placement sandbox-1"; got != want {
		t.Fatalf("calls = %q, want %q", got, want)
	}
}
