package worker

import (
	"context"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	workerv1 "github.com/renderops-ai/renderops-sandbox/shared/rpc/worker/v1"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/session"
)

// adoptingService is a session service that adopts and releases sandboxes.
type adoptingService struct {
	fakeSessionService
	held     map[string]bool
	adopted  []plane.Adoption
	released []string
	resumed  []string
}

func (a *adoptingService) GetSession(id string) (*session.Session, bool) {
	if a.held[id] {
		return &session.Session{ID: id, State: session.StatePaused}, true
	}
	return nil, false
}

func (a *adoptingService) Resume(_ context.Context, id string) error {
	a.resumed = append(a.resumed, id)
	return nil
}

func (a *adoptingService) Adopt(_ context.Context, id string, adoption plane.Adoption) error {
	a.adopted = append(a.adopted, adoption)
	a.held[id] = true
	return nil
}

func (a *adoptingService) Release(id string) error {
	a.released = append(a.released, id)
	delete(a.held, id)
	return nil
}

func adoptRequest(id, from string) *workerv1.ResumeSandboxRequest {
	return &workerv1.ResumeSandboxRequest{SandboxId: id, Adopt: &workerv1.AdoptSandbox{
		UserId: "user-1", Image: "agents", BillingModel: "payg", Vcpus: 2, MemoryMb: 1024, DiskGb: 10,
		Internet: true, IdleTimeoutS: 300, CreatedAtUnixMs: time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC).UnixMilli(),
		MaxLifetimeS: 86400, FromWorkerId: from, PausedRetentionS: 7200,
	}}
}

// A sandbox moving here is adopted with what the database knows, and
// reserves its compute like a create.
func TestResumeWithAdoptionAdoptsAnUnknownSandbox(t *testing.T) {
	svc := &adoptingService{held: map[string]bool{}}
	admission := NewAdmission(4, 4096, 100, 4, 1, 1)
	client := sandboxClient(t, NewServerWithAdmission(svc, testWorkerToken, admission))

	if _, err := client.ResumeSandbox(withToken(), adoptRequest("sandbox-1", "worker-a")); err != nil {
		t.Fatal(err)
	}
	if len(svc.adopted) != 1 {
		t.Fatalf("adopted %d times", len(svc.adopted))
	}
	got := svc.adopted[0]
	if got.UserID != "user-1" || got.Image != "agents" || got.VCPUs != 2 || got.MemoryMB != 1024 || got.DiskGB != 10 ||
		!got.Internet || got.IdleTimeoutS != 300 || got.MaxLifetimeS != 86400 || got.FromWorkerID != "worker-a" ||
		got.PausedRetentionS != 7200 ||
		!got.CreatedAt.Equal(time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("adoption = %+v", got)
	}
	if reserved := admission.Capacity().ReservedVCPUs; reserved != 2 {
		t.Fatalf("adopted sandbox reserves %d vCPUs, want 2", reserved)
	}
}

// A sandbox this worker holds resumes as before, adoption or not; one moving
// here while a stale copy from an earlier stay is still held loses the copy.
func TestResumeWithAdoptionOfAHeldSandbox(t *testing.T) {
	svc := &adoptingService{held: map[string]bool{"sandbox-1": true}}
	client := sandboxClient(t, NewServer(svc, testWorkerToken))

	if _, err := client.ResumeSandbox(withToken(), adoptRequest("sandbox-1", "")); err != nil {
		t.Fatal(err)
	}
	if len(svc.resumed) != 1 || len(svc.adopted) != 0 || len(svc.released) != 0 {
		t.Fatalf("own sandbox: resumed %v, adopted %d, released %v; want a plain resume", svc.resumed, len(svc.adopted), svc.released)
	}

	if _, err := client.ResumeSandbox(withToken(), adoptRequest("sandbox-1", "worker-a")); err != nil {
		t.Fatal(err)
	}
	if len(svc.released) != 1 || len(svc.adopted) != 1 {
		t.Fatalf("moving here: released %v, adopted %d; want the stale copy dropped, then adopted", svc.released, len(svc.adopted))
	}
}

func TestDrainingWorkerAdoptsNothing(t *testing.T) {
	svc := &adoptingService{held: map[string]bool{}}
	server := NewServer(svc, testWorkerToken)
	server.BeginDrain()
	client := sandboxClient(t, server)

	_, err := client.ResumeSandbox(withToken(), adoptRequest("sandbox-1", "worker-a"))
	if reason, _ := errorReason(err); reason != workerv1.WorkerErrorReason_WORKER_ERROR_REASON_NO_CAPACITY {
		t.Fatalf("adopt while draining = %v, want NO_CAPACITY", err)
	}
	if len(svc.adopted) != 0 {
		t.Fatal("a draining worker adopted a sandbox")
	}
}

func TestReleaseMovedDropsLocalCopies(t *testing.T) {
	svc := &adoptingService{held: map[string]bool{"sandbox-1": true}}
	admission := NewAdmission(4, 4096, 100, 4, 1, 1)
	admission.Restore("sandbox-1", 2, 1024, 10, true)
	server := NewServerWithAdmission(svc, testWorkerToken, admission)

	server.ReleaseMoved([]string{"sandbox-1"})

	if len(svc.released) != 1 || svc.held["sandbox-1"] {
		t.Fatalf("released %v", svc.released)
	}
	if reserved := admission.Capacity().ReservedDiskGB; reserved != 0 {
		t.Fatalf("a released sandbox still reserves %d GB of disk", reserved)
	}
}

// slowAdopter blocks its first adoption until released.
type slowAdopter struct {
	adoptingService
	entered chan struct{}
	release chan struct{}
}

func (s *slowAdopter) Adopt(ctx context.Context, id string, adoption plane.Adoption) error {
	if len(s.adopted) == 0 {
		close(s.entered)
		<-s.release
	}
	return s.adoptingService.Adopt(ctx, id, adoption)
}

// A second resume of a sandbox being adopted waits, then resumes the adopted
// sandbox, instead of adopting it twice or failing the first.
func TestConcurrentAdoptionsOfOneSandbox(t *testing.T) {
	svc := &slowAdopter{adoptingService: adoptingService{held: map[string]bool{}}, entered: make(chan struct{}), release: make(chan struct{})}
	admission := NewAdmission(8, 8192, 100, 8, 1, 1)
	client := sandboxClient(t, NewServerWithAdmission(svc, testWorkerToken, admission))

	first := make(chan error, 1)
	go func() {
		_, err := client.ResumeSandbox(withToken(), adoptRequest("sandbox-1", "worker-a"))
		first <- err
	}()
	<-svc.entered
	second := make(chan error, 1)
	go func() {
		_, err := client.ResumeSandbox(withToken(), adoptRequest("sandbox-1", ""))
		second <- err
	}()
	time.Sleep(50 * time.Millisecond)
	close(svc.release)
	if err := <-first; err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := <-second; err != nil {
		t.Fatalf("second: %v", err)
	}
	if len(svc.adopted) != 1 || len(svc.resumed) != 1 {
		t.Fatalf("adopted %d, resumed %v; want one adoption, then a resume", len(svc.adopted), svc.resumed)
	}
	if reserved := admission.Capacity().ReservedVCPUs; reserved != 2 {
		t.Fatalf("reserved %d vCPUs, want 2", reserved)
	}
}
