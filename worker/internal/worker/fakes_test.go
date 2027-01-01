package worker

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/executor"
	"github.com/renderops-ai/renderops-sandbox/shared/terminal"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/gitproxy"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/modelproxy"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/session"
)

// Fakes shared by the worker's tests.

type fakeSessionService struct {
	createdID      string
	createdKeep    time.Duration // the paused retention CreateWithID got
	session        *session.Session
	openedSandbox  string
	openedTerminal string
	closedTerminal string
	attachedInput  terminal.Frame
	attach         func(terminal.Stream) error
}

func (f *fakeSessionService) ResolvePortTarget(string) (int, error) { return 7, nil }

type fixedDialer struct{ address string }

func (d fixedDialer) DialContext(ctx context.Context, _ int, _ string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "tcp", d.address)
}

func (f *fakeSessionService) Create(context.Context, string, string, string, map[string]string, int, int, int, bool, time.Duration, time.Duration, time.Duration) (*session.Session, error) {
	panic("worker must use CreateWithID")
}

func (f *fakeSessionService) CreateWithID(_ context.Context, sandboxID, userID, billingModel, image string, _ map[string]string, vcpus, memoryMB, diskGB int, internet bool, _, _, pausedRetention time.Duration) (*session.Session, error) {
	f.createdID = sandboxID
	f.createdKeep = pausedRetention
	f.session = &session.Session{
		ID:           sandboxID,
		UserID:       userID,
		BillingModel: billingModel,
		Image:        image,
		VCPUs:        vcpus,
		MemoryMB:     memoryMB,
		DiskGB:       diskGB,
		Internet:     internet,
		State:        session.StateActive,
	}
	return f.session, nil
}

func (f *fakeSessionService) Execute(context.Context, string, string, string, int) (executor.ExecutionResult, error) {
	return executor.ExecutionResult{}, nil
}

func (f *fakeSessionService) Exec(context.Context, string, string, int) (executor.ExecutionResult, error) {
	return executor.ExecutionResult{}, nil
}

func (f *fakeSessionService) OpenTerminal(_ context.Context, sandboxID, terminalID, _ string, _, _ uint16) error {
	f.openedSandbox = sandboxID
	f.openedTerminal = terminalID
	return nil
}

func (f *fakeSessionService) CloseTerminal(_ context.Context, _, terminalID string) error {
	f.closedTerminal = terminalID
	return nil
}

func (f *fakeSessionService) AttachTerminal(_ context.Context, _, _ string, stream terminal.Stream) error {
	if f.attach != nil {
		return f.attach(stream)
	}
	return nil
}

func (f *fakeSessionService) Pause(context.Context, string) error   { return nil }
func (f *fakeSessionService) Resume(context.Context, string) error  { return nil }
func (f *fakeSessionService) Destroy(context.Context, string) error { return nil }
func (f *fakeSessionService) GetSession(string) (*session.Session, bool) {
	return f.session, f.session != nil
}
func (f *fakeSessionService) Stats() map[string]int {
	count := 0
	if f.session != nil {
		count = 1
	}
	return map[string]int{"active_sessions": count, "total_sessions": count}
}

// sizedSessionService is a session service with pools for some sizes only.
type sizedSessionService struct {
	fakeSessionService
	serves map[string]bool // "image vcpus/memory/disk"
}

func (f *sizedSessionService) Serves(image string, vcpus, memoryMB, diskGB int) bool {
	return f.serves[fmt.Sprintf("%s %d/%d/%d", image, vcpus, memoryMB, diskGB)]
}

// optionsSessionService records which exec path the worker took.
type optionsSessionService struct {
	fakeSessionService
	plainExecs int
	options    []session.ExecOptions
	optionsErr error
}

func (f *optionsSessionService) Exec(context.Context, string, string, int) (executor.ExecutionResult, error) {
	f.plainExecs++
	return executor.ExecutionResult{Stdout: "plain\n"}, nil
}

func (f *optionsSessionService) ExecWithOptions(_ context.Context, _, _ string, _ int, opts session.ExecOptions) (executor.ExecutionResult, error) {
	f.options = append(f.options, opts)
	return executor.ExecutionResult{Stdout: "options\n"}, f.optionsErr
}

type recordingGitProxy struct {
	bound    []string
	slot     int
	grant    gitproxy.Grant
	unbound  []string
	listenEr error
}

func (r *recordingGitProxy) Bind(id string, slot int, grant gitproxy.Grant) error {
	if err := grant.Validate(time.Now()); err != nil {
		return err
	}
	if r.listenEr != nil {
		return r.listenEr
	}
	r.bound, r.slot, r.grant = append(r.bound, id), slot, grant
	return nil
}

func (r *recordingGitProxy) Unbind(id string) { r.unbound = append(r.unbound, id) }

type recordingModelProxy struct {
	bound   []string
	slot    int
	grant   modelproxy.Grant
	unbound []string
}

func (r *recordingModelProxy) Bind(id string, slot int, grant modelproxy.Grant) error {
	if err := grant.Validate(time.Now()); err != nil {
		return err
	}
	r.bound, r.slot, r.grant = append(r.bound, id), slot, grant
	return nil
}

func (r *recordingModelProxy) Unbind(id string) { r.unbound = append(r.unbound, id) }
