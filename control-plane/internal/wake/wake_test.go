package wake

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// fakeEC2 holds instance states; StartInstances moves stopped ones to pending.
type fakeEC2 struct {
	states    map[string]types.InstanceStateName
	describes int
	starts    [][]string
	err       error
}

func (f *fakeEC2) DescribeInstances(_ context.Context, in *ec2.DescribeInstancesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	f.describes++
	if f.err != nil {
		return nil, f.err
	}
	var instances []types.Instance
	for _, id := range in.InstanceIds {
		instances = append(instances, types.Instance{InstanceId: aws.String(id), State: &types.InstanceState{Name: f.states[id]}})
	}
	return &ec2.DescribeInstancesOutput{Reservations: []types.Reservation{{Instances: instances}}}, nil
}

func (f *fakeEC2) StartInstances(_ context.Context, in *ec2.StartInstancesInput, _ ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error) {
	f.starts = append(f.starts, in.InstanceIds)
	for _, id := range in.InstanceIds {
		f.states[id] = types.InstanceStateNamePending
	}
	return &ec2.StartInstancesOutput{}, nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }
func newWaker(f *fakeEC2, c *clock) *Waker {
	w := New(f, []string{"i-0aaa", "i-0bbb"})
	w.now = c.now
	return w
}

// A stopped worker is started once; while it boots, and for a while after EC2
// reports it running, it counts as starting; after that, no capacity is real.
func TestWakeStartsStoppedWorkers(t *testing.T) {
	f := &fakeEC2{states: map[string]types.InstanceStateName{"i-0aaa": types.InstanceStateNameStopped, "i-0bbb": types.InstanceStateNameRunning}}
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	w := newWaker(f, c)

	starting, err := w.Wake(context.Background())
	if err != nil || !starting {
		t.Fatalf("first wake = %v, %v; want starting", starting, err)
	}
	if len(f.starts) != 1 || len(f.starts[0]) != 1 || f.starts[0][0] != "i-0aaa" {
		t.Fatalf("started %v; want only the stopped i-0aaa", f.starts)
	}

	// A burst within checkEvery reuses the answer without asking EC2.
	c.add(5 * time.Second)
	if starting, _ := w.Wake(context.Background()); !starting || f.describes != 1 {
		t.Fatalf("burst wake = %v after %d describes; want the cached answer", starting, f.describes)
	}

	// Running, but booting and registering: still starting, not started again.
	f.states["i-0aaa"] = types.InstanceStateNameRunning
	c.add(2 * time.Minute)
	if starting, _ := w.Wake(context.Background()); !starting || len(f.starts) != 1 {
		t.Fatalf("wake while booting = %v, starts %d; want starting, no new start", starting, len(f.starts))
	}

	// Long after: both are up, so the lack of capacity is real.
	c.add(bootGrace)
	if starting, _ := w.Wake(context.Background()); starting {
		t.Fatal("wake with every worker up = starting; want false")
	}
}

// Workers that are booting or still stopping count as starting without a
// start call (a stopping one is started on a later wake, once stopped).
func TestWakeWaitsForPendingAndStopping(t *testing.T) {
	f := &fakeEC2{states: map[string]types.InstanceStateName{"i-0aaa": types.InstanceStateNameStopping, "i-0bbb": types.InstanceStateNamePending}}
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	w := newWaker(f, c)
	if starting, err := w.Wake(context.Background()); err != nil || !starting || len(f.starts) != 0 {
		t.Fatalf("wake = %v, %v, starts %v; want starting with no start call", starting, err, f.starts)
	}
	f.states["i-0aaa"] = types.InstanceStateNameStopped
	c.add(checkEvery)
	if starting, _ := w.Wake(context.Background()); !starting || len(f.starts) != 1 {
		t.Fatalf("wake after it stopped = %v, starts %v; want it started", starting, f.starts)
	}
}

func TestWakeReportsEC2Errors(t *testing.T) {
	f := &fakeEC2{states: map[string]types.InstanceStateName{}, err: errors.New("access denied")}
	w := newWaker(f, &clock{t: time.Unix(1_800_000_000, 0)})
	if starting, err := w.Wake(context.Background()); err == nil || starting {
		t.Fatalf("wake = %v, %v; want the EC2 error", starting, err)
	}
}

type fakeOrchestrator struct {
	Orchestrator
	err error
}

func (o fakeOrchestrator) Provision(context.Context, orchestrator.ProvisionRequest) (orchestrator.Placement, error) {
	return orchestrator.Placement{}, o.err
}

func (o fakeOrchestrator) Resume(context.Context, string) error { return o.err }

// No capacity with a worker starting becomes ErrWorkerStarting (still a
// no-capacity error underneath); with every worker up it stays no capacity;
// other errors and successes pass through untouched.
func TestWakingOrchestrator(t *testing.T) {
	noCapacity := orchestrator.ErrNoCapacity

	stopped := &fakeEC2{states: map[string]types.InstanceStateName{"i-0aaa": types.InstanceStateNameStopped, "i-0bbb": types.InstanceStateNameStopped}}
	orch := WakingOrchestrator(fakeOrchestrator{err: noCapacity}, newWaker(stopped, &clock{t: time.Unix(1_800_000_000, 0)}))
	_, err := orch.Provision(context.Background(), orchestrator.ProvisionRequest{})
	if !errors.Is(err, ErrWorkerStarting) || !errors.Is(err, noCapacity) {
		t.Fatalf("provision = %v; want ErrWorkerStarting wrapping no capacity", err)
	}

	up := &fakeEC2{states: map[string]types.InstanceStateName{"i-0aaa": types.InstanceStateNameRunning, "i-0bbb": types.InstanceStateNameRunning}}
	orch = WakingOrchestrator(fakeOrchestrator{err: plane.ErrNoCapacity}, newWaker(up, &clock{t: time.Unix(1_800_000_000, 0)}))
	if err := orch.Resume(context.Background(), "sb"); errors.Is(err, ErrWorkerStarting) || !errors.Is(err, plane.ErrNoCapacity) {
		t.Fatalf("resume with every worker up = %v; want plain no capacity", err)
	}

	other := errors.New("orchestrator down")
	orch = WakingOrchestrator(fakeOrchestrator{err: other}, newWaker(stopped, &clock{t: time.Unix(1_800_000_000, 0)}))
	if err := orch.Resume(context.Background(), "sb"); !errors.Is(err, other) || errors.Is(err, ErrWorkerStarting) {
		t.Fatalf("resume with another error = %v; want it unchanged", err)
	}

	plain := fakeOrchestrator{err: noCapacity}
	if got := WakingOrchestrator(plain, nil); got != Orchestrator(plain) {
		t.Fatal("a nil waker must return the orchestrator unchanged")
	}
}
