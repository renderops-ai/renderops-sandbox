// Package wake starts stopped sandbox workers when the control plane needs
// capacity. Workers stop themselves after a while with no sandbox running
// (ops/worker/idle-stop.sh); a create or resume that then finds no capacity
// starts the configured workers (EC2 StartInstances) and tells the client to
// come back in a few minutes, instead of failing with no capacity.
package wake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// ErrWorkerStarting means no worker had room, so a stopped worker is being
// started: the same request works once it is up. It wraps the no-capacity
// error it replaces.
var ErrWorkerStarting = errors.New("a sandbox worker is starting")

// RetryAfter is how long a client is told to wait: a bare-metal worker takes
// about three minutes to boot and register with the orchestrator.
const RetryAfter = 3 * time.Minute

const (
	// checkEvery reuses the last answer for a burst of requests, so EC2 is
	// asked at most this often.
	checkEvery = 15 * time.Second
	// bootGrace is how long a worker this waker started still counts as
	// starting after EC2 reports it running: the OS boots, the worker
	// rebuilds its local disk and registers.
	bootGrace = 10 * time.Minute
	// callTimeout bounds the EC2 calls of one wake.
	callTimeout = 10 * time.Second
)

// EC2 is the part of the EC2 API a Waker uses.
type EC2 interface {
	DescribeInstances(ctx context.Context, in *ec2.DescribeInstancesInput, opts ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
	StartInstances(ctx context.Context, in *ec2.StartInstancesInput, opts ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error)
}

// Waker starts the configured worker instances when they are stopped.
type Waker struct {
	ec2 EC2
	ids []string
	now func() time.Time

	mu        sync.Mutex
	startedAt map[string]time.Time // instances this waker started
	checkedAt time.Time
	starting  bool // the last answer, reused within checkEvery
}

// New returns a Waker for the worker instances ids.
func New(client EC2, ids []string) *Waker {
	return &Waker{ec2: client, ids: ids, now: time.Now, startedAt: map[string]time.Time{}}
}

// Connect returns a Waker for the worker instances ids in region, calling EC2
// with this machine's credentials (its instance role).
func Connect(ctx context.Context, region string, ids []string) (*Waker, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return nil, fmt.Errorf("load AWS config: %w", err)
	}
	return New(ec2.NewFromConfig(cfg), ids), nil
}

// Wake starts the configured workers that are stopped and reports whether a
// worker is on its way up: one it started now, one still stopping (started on
// a later call), one booting, or one it started less than bootGrace ago. False
// means every worker is already up, so a lack of capacity is real.
func (w *Waker) Wake(ctx context.Context) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	if !w.checkedAt.IsZero() && now.Sub(w.checkedAt) < checkEvery {
		return w.starting, nil
	}
	out, err := w.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: w.ids})
	if err != nil {
		return false, fmt.Errorf("describe worker instances: %w", err)
	}
	var stopped []string
	starting := false
	for _, reservation := range out.Reservations {
		for _, instance := range reservation.Instances {
			if instance.InstanceId == nil || instance.State == nil {
				continue
			}
			id := *instance.InstanceId
			switch instance.State.Name {
			case types.InstanceStateNameStopped:
				stopped = append(stopped, id)
			case types.InstanceStateNameStopping, types.InstanceStateNamePending:
				starting = true
			case types.InstanceStateNameRunning:
				if at, ok := w.startedAt[id]; ok && now.Sub(at) < bootGrace {
					starting = true
				}
			}
		}
	}
	if len(stopped) > 0 {
		if _, err := w.ec2.StartInstances(ctx, &ec2.StartInstancesInput{InstanceIds: stopped}); err != nil {
			return false, fmt.Errorf("start worker instances %v: %w", stopped, err)
		}
		for _, id := range stopped {
			w.startedAt[id] = now
		}
		slog.Info("started stopped workers for capacity", "component", "wake", "instances", stopped)
		starting = true
	}
	w.checkedAt, w.starting = now, starting
	return starting, nil
}

// Orchestrator is the orchestrator client the control plane uses
// (controlplane.Orchestrator).
type Orchestrator interface {
	Provision(ctx context.Context, request orchestrator.ProvisionRequest) (orchestrator.Placement, error)
	Placement(ctx context.Context, sandboxID string) (orchestrator.Placement, error)
	Pause(ctx context.Context, sandboxID string) error
	Resume(ctx context.Context, sandboxID string) error
	Destroy(ctx context.Context, sandboxID string) error
}

// WakingOrchestrator returns orch, except that a Provision or Resume that
// finds no capacity wakes the workers; when one is starting the error becomes
// ErrWorkerStarting. A nil waker returns orch as it is.
func WakingOrchestrator(orch Orchestrator, waker *Waker) Orchestrator {
	if waker == nil {
		return orch
	}
	return wakingOrchestrator{Orchestrator: orch, waker: waker}
}

type wakingOrchestrator struct {
	Orchestrator
	waker *Waker
}

func (o wakingOrchestrator) Provision(ctx context.Context, request orchestrator.ProvisionRequest) (orchestrator.Placement, error) {
	placement, err := o.Orchestrator.Provision(ctx, request)
	return placement, o.check(ctx, err)
}

func (o wakingOrchestrator) Resume(ctx context.Context, sandboxID string) error {
	return o.check(ctx, o.Orchestrator.Resume(ctx, sandboxID))
}

// check wakes the workers after a no-capacity error. A failed wake keeps the
// original error: the client sees no capacity, the log says why.
func (o wakingOrchestrator) check(ctx context.Context, err error) error {
	if err == nil || !(errors.Is(err, orchestrator.ErrNoCapacity) || errors.Is(err, plane.ErrNoCapacity)) {
		return err
	}
	wakeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
	defer cancel()
	starting, wakeErr := o.waker.Wake(wakeCtx)
	if wakeErr != nil {
		slog.Error("waking stopped workers failed", "component", "wake", "err", wakeErr)
		return err
	}
	if !starting {
		return err
	}
	return fmt.Errorf("%w: %w", ErrWorkerStarting, err)
}
