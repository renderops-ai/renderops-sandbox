package agent

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/exitreason"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	workerv1 "github.com/renderops-ai/renderops-sandbox/shared/rpc/worker/v1"
	"github.com/renderops-ai/renderops-sandbox/shared/terminal"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// fakeSandboxWorker is a worker's sandbox service. It records each call's
// token, remaining deadline and exit reason, and fails every call with err
// when set.
type fakeSandboxWorker struct {
	workerv1.UnimplementedWorkerSandboxServiceServer
	err error

	mu          sync.Mutex
	tokens      [][]string
	deadlines   map[string]time.Duration // by method
	exitReasons []string
}

func (f *fakeSandboxWorker) record(ctx context.Context, method string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens = append(f.tokens, metadata.ValueFromIncomingContext(ctx, workerTokenMetadata))
	if deadline, ok := ctx.Deadline(); ok {
		if f.deadlines == nil {
			f.deadlines = make(map[string]time.Duration)
		}
		f.deadlines[method] = time.Until(deadline)
	}
}

func (f *fakeSandboxWorker) ExecCommand(ctx context.Context, request *workerv1.ExecCommandRequest) (*workerv1.ExecCommandResponse, error) {
	f.record(ctx, "exec")
	if f.err != nil {
		return nil, f.err
	}
	return &workerv1.ExecCommandResponse{Result: &workerv1.ExecResult{Stdout: append([]byte("ran "), request.GetCommand()...)}}, nil
}

func (f *fakeSandboxWorker) RunCode(ctx context.Context, _ *workerv1.RunCodeRequest) (*workerv1.RunCodeResponse, error) {
	f.record(ctx, "run")
	return &workerv1.RunCodeResponse{Result: &workerv1.ExecResult{}}, f.err
}

func (f *fakeSandboxWorker) PauseSandbox(ctx context.Context, _ *workerv1.PauseSandboxRequest) (*workerv1.PauseSandboxResponse, error) {
	f.record(ctx, "pause")
	return &workerv1.PauseSandboxResponse{}, f.err
}

func (f *fakeSandboxWorker) DestroySandbox(ctx context.Context, request *workerv1.DestroySandboxRequest) (*workerv1.DestroySandboxResponse, error) {
	f.record(ctx, "destroy")
	f.mu.Lock()
	f.exitReasons = append(f.exitReasons, request.GetExitReason())
	f.mu.Unlock()
	return &workerv1.DestroySandboxResponse{}, f.err
}

// countingListener counts the connections a worker accepts.
type countingListener struct {
	net.Listener
	accepted atomic.Int32
}

func (l *countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return conn, err
}

// startWorker serves the sandbox and terminal services on one local port,
// like a worker, and returns its endpoint URL.
func startWorker(t *testing.T, sandbox *fakeSandboxWorker, terminals *fakeTerminalWorker) (string, *countingListener) {
	t.Helper()
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := &countingListener{Listener: inner}
	server := grpc.NewServer()
	workerv1.RegisterWorkerSandboxServiceServer(server, sandbox)
	workerv1.RegisterWorkerTerminalServiceServer(server, terminals)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return "http://" + listener.Addr().String(), listener
}

func newTestPool(t *testing.T) *Pool {
	t.Helper()
	pool := NewPool("worker-secret")
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}

// Load does not open connections: concurrent calls of every kind to a worker
// share one, each presenting the token once.
func TestPoolSharesOneConnectionPerWorker(t *testing.T) {
	sandbox, terminals := &fakeSandboxWorker{}, &fakeTerminalWorker{}
	endpoint, listener := startWorker(t, sandbox, terminals)
	pool := newTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errs := make(chan error, 100)
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A client per call, as callers get one per placement.
			result, err := pool.Worker(endpoint).Exec(ctx, "sandbox-1", plane.ExecRequest{Command: "true"})
			if err == nil && result.Stdout != "ran true" {
				err = errors.New("unexpected stdout " + result.Stdout)
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("exec: %v", err)
		}
	}
	if err := NewTerminalPool(pool).OpenTerminal(ctx, endpoint, "sandbox-1", "term_1", "/bin/bash", 120, 32, terminal.Command{}); err != nil {
		t.Fatalf("open terminal: %v", err)
	}

	if accepted := listener.accepted.Load(); accepted != 1 {
		t.Fatalf("worker accepted %d connections, want 1", accepted)
	}
	sandbox.mu.Lock()
	defer sandbox.mu.Unlock()
	for i, tokens := range sandbox.tokens {
		if !slices.Equal(tokens, []string{"worker-secret"}) {
			t.Fatalf("call %d tokens = %v", i, tokens)
		}
	}
}

func TestExecTimeoutAllowsCommandTimeoutPlusMargin(t *testing.T) {
	for _, tc := range []struct {
		timeoutS int
		want     time.Duration
	}{
		{timeoutS: 0, want: callTimeout},  // worker default (30s) fits the regular timeout
		{timeoutS: 10, want: callTimeout}, // short commands keep the regular timeout
		{timeoutS: 90, want: 90*time.Second + ExecMargin},
		{timeoutS: 300, want: 300*time.Second + ExecMargin}, // policy max
		{timeoutS: 900, want: 900*time.Second + ExecMargin}, // git workspace checkout
	} {
		if got := execTimeout(tc.timeoutS); got != tc.want {
			t.Errorf("timeout_s=%d: %v, want %v", tc.timeoutS, got, tc.want)
		}
	}
}

// Each call reaches the worker with its own deadline: an exec its command's
// timeout plus the margin, pause and resume the lifecycle timeout, the rest
// the regular one.
func TestCallsCarryTheirDeadline(t *testing.T) {
	sandbox := &fakeSandboxWorker{}
	endpoint, _ := startWorker(t, sandbox, &fakeTerminalWorker{})
	worker := newTestPool(t).Worker(endpoint)
	ctx := context.Background()

	if _, err := worker.Exec(ctx, "sandbox-1", plane.ExecRequest{Command: "sleep 90", TimeoutS: 90}); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Run(ctx, "sandbox-1", plane.RunRequest{Code: "1", Language: "python"}); err != nil {
		t.Fatal(err)
	}
	if err := worker.Pause(ctx, "sandbox-1"); err != nil {
		t.Fatal(err)
	}

	sandbox.mu.Lock()
	defer sandbox.mu.Unlock()
	for method, want := range map[string]time.Duration{
		"exec":  90*time.Second + ExecMargin,
		"run":   callTimeout,
		"pause": LifecycleTimeout,
	} {
		if got := sandbox.deadlines[method]; got > want || got < want-5*time.Second {
			t.Errorf("%s arrived with %v left, want about %v", method, got, want)
		}
	}
}

func TestDestroySendsTheExitReason(t *testing.T) {
	sandbox := &fakeSandboxWorker{}
	endpoint, _ := startWorker(t, sandbox, &fakeTerminalWorker{})
	worker := newTestPool(t).Worker(endpoint)

	if err := worker.Destroy(exitreason.With(context.Background(), exitreason.Deleted), "sandbox-1"); err != nil {
		t.Fatal(err)
	}
	if err := worker.Destroy(context.Background(), "sandbox-2"); err != nil {
		t.Fatal(err)
	}
	sandbox.mu.Lock()
	defer sandbox.mu.Unlock()
	if want := []string{exitreason.Deleted, exitreason.Unknown}; !slices.Equal(sandbox.exitReasons, want) {
		t.Fatalf("exit reasons = %v, want %v", sandbox.exitReasons, want)
	}
}

// The worker's typed outcomes come back as the plane errors callers act on.
func TestWorkerErrorsComeBackTyped(t *testing.T) {
	detailed := func(code codes.Code, message string, detail *workerv1.WorkerError) error {
		st, err := status.New(code, message).WithDetails(detail)
		if err != nil {
			t.Fatal(err)
		}
		return st.Err()
	}
	for name, test := range map[string]struct {
		workerErr error
		check     func(error) bool
	}{
		"no capacity": {
			workerErr: detailed(codes.ResourceExhausted, "worker has insufficient capacity",
				&workerv1.WorkerError{Reason: workerv1.WorkerErrorReason_WORKER_ERROR_REASON_NO_CAPACITY}),
			check: func(err error) bool { return errors.Is(err, plane.ErrNoCapacity) },
		},
		"not found": {
			workerErr: detailed(codes.NotFound, "session sandbox-1 not found",
				&workerv1.WorkerError{Reason: workerv1.WorkerErrorReason_WORKER_ERROR_REASON_SANDBOX_NOT_FOUND}),
			check: func(err error) bool {
				return errors.Is(err, plane.ErrSandboxNotFound) && strings.Contains(err.Error(), "session sandbox-1 not found")
			},
		},
		"not active": {
			workerErr: detailed(codes.FailedPrecondition, "session is not active",
				&workerv1.WorkerError{Reason: workerv1.WorkerErrorReason_WORKER_ERROR_REASON_SANDBOX_NOT_ACTIVE}),
			check: func(err error) bool { return errors.Is(err, plane.ErrSandboxNotActive) },
		},
		"lost": {
			workerErr: detailed(codes.FailedPrecondition, "sandbox lost",
				&workerv1.WorkerError{Reason: workerv1.WorkerErrorReason_WORKER_ERROR_REASON_SANDBOX_LOST, LostReason: "VM crashed (out of memory)"}),
			check: func(err error) bool {
				var lost *plane.LostError
				return errors.As(err, &lost) && lost.Reason == "VM crashed (out of memory)"
			},
		},
		"anything else": {
			workerErr: status.Error(codes.Internal, "create sandbox: boot failed"),
			check: func(err error) bool {
				return err.Error() == "agent Internal: create sandbox: boot failed" && !errors.Is(err, plane.ErrSandboxNotFound)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			endpoint, _ := startWorker(t, &fakeSandboxWorker{err: test.workerErr}, &fakeTerminalWorker{})
			_, err := newTestPool(t).Worker(endpoint).Exec(context.Background(), "sandbox-1", plane.ExecRequest{Command: "true"})
			if !test.check(err) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestUnreachableWorkerReadsAsUnreachable(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "http://" + listener.Addr().String()
	_ = listener.Close() // nothing listens there now

	_, err = newTestPool(t).Worker(endpoint).Exec(context.Background(), "sandbox-1", plane.ExecRequest{Command: "true"})
	if !errors.Is(err, plane.ErrUnreachable) || !strings.HasPrefix(err.Error(), "agent unreachable: ") {
		t.Fatalf("error = %v, want agent unreachable", err)
	}
}

func TestInvalidEndpointFailsEveryCall(t *testing.T) {
	worker := newTestPool(t).Worker("10.0.2.146:9876") // no scheme
	if _, err := worker.Exec(context.Background(), "sandbox-1", plane.ExecRequest{Command: "true"}); err == nil ||
		!strings.Contains(err.Error(), "invalid private worker endpoint") {
		t.Fatalf("exec error = %v", err)
	}
	if err := worker.Destroy(context.Background(), "sandbox-1"); err == nil {
		t.Fatal("destroy on an invalid endpoint succeeded")
	}
}

// serveSandboxWorker serves sandbox on address until the returned stop.
func serveSandboxWorker(t *testing.T, address string, sandbox *fakeSandboxWorker) (stop func()) {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	workerv1.RegisterWorkerSandboxServiceServer(server, sandbox)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return server.Stop
}

// A worker that restarts is reachable again within seconds: calls made while
// it was down must not leave the connection waiting out a long backoff.
func TestPoolReconnectsToARestartedWorker(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := probe.Addr().String()
	_ = probe.Close()

	stop := serveSandboxWorker(t, address, &fakeSandboxWorker{})
	worker := newTestPool(t).Worker("http://" + address)
	exec := func() error {
		_, err := worker.Exec(context.Background(), "sandbox-1", plane.ExecRequest{Command: "true"})
		return err
	}
	if err := exec(); err != nil {
		t.Fatalf("before the restart: %v", err)
	}

	stop()
	for down := time.Now(); time.Since(down) < 3*time.Second; time.Sleep(100 * time.Millisecond) {
		if exec() == nil {
			t.Fatal("call succeeded while the worker was down")
		}
	}
	serveSandboxWorker(t, address, &fakeSandboxWorker{})

	back := time.Now()
	for exec() != nil {
		if time.Since(back) > 8*time.Second {
			t.Fatal("worker still unreachable 8 s after it came back")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestClosedPoolRefusesCalls(t *testing.T) {
	endpoint, _ := startWorker(t, &fakeSandboxWorker{}, &fakeTerminalWorker{})
	pool := NewPool("worker-secret")
	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Worker(endpoint).Exec(context.Background(), "sandbox-1", plane.ExecRequest{Command: "true"}); !errors.Is(err, errPoolClosed) {
		t.Fatalf("error = %v, want errPoolClosed", err)
	}
}

func TestWorkerAddress(t *testing.T) {
	for endpoint, want := range map[string]string{
		"http://10.0.2.146:9876": "10.0.2.146:9876",
		"http://worker-1":        "worker-1:80",
		"https://10.0.2.146":     "",
		"10.0.2.146:9876":        "",
	} {
		got, err := workerAddress(endpoint)
		if (err != nil) != (want == "") || got != want {
			t.Errorf("workerAddress(%q) = %q, %v; want %q", endpoint, got, err, want)
		}
	}
}
