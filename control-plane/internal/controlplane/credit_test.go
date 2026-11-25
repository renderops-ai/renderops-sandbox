package controlplane

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/db/platform"
	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

type fakeCredit struct {
	credit map[string]bool // user -> has credit
	owners map[string]string
}

func (f fakeCredit) HasCredit(_ context.Context, userID string) (bool, error) {
	return f.credit[userID], nil
}

func (f fakeCredit) GetSandbox(_ context.Context, id string) (platform.SandboxRef, bool, error) {
	owner, ok := f.owners[id]
	return platform.SandboxRef{ID: id, UserID: owner}, ok, nil
}

type countingOrchestrator struct {
	resumes, provisions int
}

func (o *countingOrchestrator) Placement(context.Context, string) (orchestrator.Placement, error) {
	return orchestrator.Placement{State: "paused"}, nil
}

func (o *countingOrchestrator) Resume(context.Context, string) error {
	o.resumes++
	return nil
}

func (o *countingOrchestrator) Provision(context.Context, orchestrator.ProvisionRequest) (orchestrator.Placement, error) {
	o.provisions++
	return orchestrator.Placement{}, nil
}

// Starting and resuming need credit; without it nothing reaches the
// orchestrator and the error is ErrInsufficientBalance.
func TestStartsNeedCredit(t *testing.T) {
	db := fakeCredit{
		credit: map[string]bool{"paid": true, "broke": false},
		owners: map[string]string{"sb-paid": "paid", "sb-broke": "broke"},
	}
	orch := &countingOrchestrator{}
	resumer := creditResumer{placementResumer: orch, db: db}
	prov := creditProvisioner{provisioner: orch, db: db}

	if err := resumer.Resume(context.Background(), "sb-broke"); !errors.Is(err, plane.ErrInsufficientBalance) {
		t.Fatalf("resume without credit = %v, want ErrInsufficientBalance", err)
	}
	if _, err := prov.Provision(context.Background(), orchestrator.ProvisionRequest{CreateRequest: plane.CreateRequest{UserID: "broke"}}); !errors.Is(err, plane.ErrInsufficientBalance) {
		t.Fatalf("provision without credit = %v, want ErrInsufficientBalance", err)
	}
	if orch.resumes != 0 || orch.provisions != 0 {
		t.Fatalf("refused starts reached the orchestrator: %+v", orch)
	}

	if err := resumer.Resume(context.Background(), "sb-paid"); err != nil {
		t.Fatal(err)
	}
	if _, err := prov.Provision(context.Background(), orchestrator.ProvisionRequest{CreateRequest: plane.CreateRequest{UserID: "paid"}}); err != nil {
		t.Fatal(err)
	}
	// The automatic resume before a command goes through the same check.
	if _, err := activePlacement(context.Background(), creditResumer{placementResumer: orch, db: db}, "sb-broke"); !errors.Is(err, plane.ErrInsufficientBalance) {
		t.Fatalf("auto-resume without credit = %v, want ErrInsufficientBalance", err)
	}
	if orch.resumes != 1 || orch.provisions != 1 {
		t.Fatalf("paid starts: %+v, want one resume and one provision", orch)
	}
	// A sandbox that isn't found is left to the resume to report.
	if err := resumer.Resume(context.Background(), "sb-gone"); err != nil {
		t.Fatal(err)
	}
}

type fakeUnpaid struct {
	list []platform.UnpaidSandbox
	err  error
}

func (f fakeUnpaid) RunningSandboxesWithoutCredit(context.Context, int) ([]platform.UnpaidSandbox, error) {
	return f.list, f.err
}

type recordingPauser struct {
	mu     sync.Mutex
	paused []string
	fail   string
}

func (p *recordingPauser) Pause(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if id == p.fail {
		return errors.New("worker unreachable")
	}
	p.paused = append(p.paused, id)
	return nil
}

// The sweep pauses every running sandbox of an account without credit, keeps
// going past one that fails (the next pass retries it), and does nothing when
// there is nothing to pause or the list can't be read.
func TestCreditSweepPausesUnpaidSandboxes(t *testing.T) {
	list := []platform.UnpaidSandbox{{ID: "a", UserID: "u1"}, {ID: "b", UserID: "u1"}, {ID: "c", UserID: "u2"}}
	pauser := &recordingPauser{fail: "b"}
	paused, failed := sweepUnpaid(context.Background(), fakeUnpaid{list: list}, pauser)
	if paused != 2 || failed != 1 || len(pauser.paused) != 2 {
		t.Fatalf("paused %d, failed %d (%v); want 2 and 1", paused, failed, pauser.paused)
	}

	if paused, failed := sweepUnpaid(context.Background(), fakeUnpaid{}, pauser); paused != 0 || failed != 0 {
		t.Fatalf("empty sweep: paused %d, failed %d", paused, failed)
	}
	if paused, failed := sweepUnpaid(context.Background(), fakeUnpaid{err: errors.New("db down")}, pauser); paused != 0 || failed != 0 {
		t.Fatalf("sweep with a read error: paused %d, failed %d", paused, failed)
	}
}
