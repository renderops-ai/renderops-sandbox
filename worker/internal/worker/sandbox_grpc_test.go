package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/executor"
	"github.com/renderops-ai/renderops-sandbox/shared/exitreason"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	workerv1 "github.com/renderops-ai/renderops-sandbox/shared/rpc/worker/v1"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/session"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const testWorkerToken = "worker-secret"

// sandboxClient serves ops over an in-memory connection with the worker's
// token check, so each test also crosses the wire encoding.
func sandboxClient(t *testing.T, ops *Server) workerv1.WorkerSandboxServiceClient {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(grpc.UnaryInterceptor(UnaryTokenAuth(testWorkerToken)))
	workerv1.RegisterWorkerSandboxServiceServer(server, NewSandboxGRPCServer(ops, nil))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient("passthrough:///worker",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return workerv1.NewWorkerSandboxServiceClient(conn)
}

func withToken() context.Context {
	return metadata.AppendToOutgoingContext(context.Background(), workerTokenMetadata, testWorkerToken)
}

// errorReason is the WorkerError detail a failed call carries, if any.
func errorReason(err error) (workerv1.WorkerErrorReason, string) {
	for _, detail := range status.Convert(err).Details() {
		if workerErr, ok := detail.(*workerv1.WorkerError); ok {
			return workerErr.GetReason(), workerErr.GetLostReason()
		}
	}
	return workerv1.WorkerErrorReason_WORKER_ERROR_REASON_UNSPECIFIED, ""
}

func TestSandboxGRPCCreateUsesControlPlaneSandboxID(t *testing.T) {
	service := &fakeSessionService{}
	client := sandboxClient(t, NewServer(service, testWorkerToken))

	created, err := client.CreateSandbox(withToken(), &workerv1.CreateSandboxRequest{
		SandboxId: "sandbox-from-control-plane", UserId: "user-1", Image: "alpine",
		Vcpus: 2, MemoryMb: 512, DiskGb: 4, Internet: true, PausedRetentionS: 3600,
	})
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if service.createdID != "sandbox-from-control-plane" || created.GetSandboxId() != "sandbox-from-control-plane" {
		t.Fatalf("session got id %q, response %q", service.createdID, created.GetSandboxId())
	}
	if service.createdKeep != time.Hour {
		t.Fatalf("session got paused retention %v, want 1h", service.createdKeep)
	}
	if created.GetVcpus() != 2 || created.GetMemoryMb() != 512 || created.GetDiskGb() != 4 || created.GetState() != "active" {
		t.Fatalf("unexpected shape: %+v", created)
	}
}

func TestSandboxGRPCRequiresWorkerToken(t *testing.T) {
	service := &fakeSessionService{}
	client := sandboxClient(t, NewServer(service, testWorkerToken))

	_, err := client.CreateSandbox(context.Background(), &workerv1.CreateSandboxRequest{SandboxId: "sandbox-1"})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("code = %v, want Unauthenticated", status.Code(err))
	}
	if service.createdID != "" {
		t.Fatalf("session created without a token: %q", service.createdID)
	}
}

func TestSandboxGRPCDrainingWorkerRejectsCreates(t *testing.T) {
	service := &fakeSessionService{}
	ops := NewServer(service, testWorkerToken)
	ops.BeginDrain()
	client := sandboxClient(t, ops)

	_, err := client.CreateSandbox(withToken(), &workerv1.CreateSandboxRequest{SandboxId: "sandbox-1"})
	// No capacity, so the orchestrator places the sandbox on another worker.
	reason, _ := errorReason(err)
	if reason != workerv1.WorkerErrorReason_WORKER_ERROR_REASON_NO_CAPACITY || service.createdID != "" {
		t.Fatalf("err = %v, created %q", err, service.createdID)
	}
}

// No capacity is typed so the orchestrator tries another worker, whether the
// worker lacks a pool for the size or its reservations are full.
func TestSandboxGRPCNoCapacityIsTyped(t *testing.T) {
	full := NewAdmission(1, 128, 1, 1, 1, 1)
	if err := full.ReserveCreate(plane.CreateRequest{SandboxID: "existing", VCPUs: 1, MemoryMB: 128, DiskGB: 1}); err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		service *sizedSessionService
		ops     func(session.Service) *Server
		request *workerv1.CreateSandboxRequest
	}{
		"size without a pool": {
			service: &sizedSessionService{serves: map[string]bool{"agents 2/8192/32": true}},
			ops: func(svc session.Service) *Server {
				return NewServerWithAdmission(svc, testWorkerToken, NewAdmission(64, 1<<20, 1000, 10, 1, 1))
			},
			request: &workerv1.CreateSandboxRequest{SandboxId: "big", Image: "agents", Vcpus: 8, MemoryMb: 32768, DiskGb: 64},
		},
		"reservations full": {
			service: &sizedSessionService{serves: map[string]bool{"alpine 1/128/1": true}},
			ops: func(svc session.Service) *Server {
				return NewServerWithAdmission(svc, testWorkerToken, full)
			},
			request: &workerv1.CreateSandboxRequest{SandboxId: "rejected", Image: "alpine", Vcpus: 1, MemoryMb: 128, DiskGb: 1},
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := sandboxClient(t, test.ops(test.service))
			_, err := client.CreateSandbox(withToken(), test.request)
			reason, _ := errorReason(err)
			if status.Code(err) != codes.ResourceExhausted || reason != workerv1.WorkerErrorReason_WORKER_ERROR_REASON_NO_CAPACITY {
				t.Fatalf("code = %v reason = %v (%v)", status.Code(err), reason, err)
			}
			if test.service.createdID != "" {
				t.Fatalf("session create was called for %q", test.service.createdID)
			}
		})
	}
}

// rawOutputService prints bytes that are not valid UTF-8.
type rawOutputService struct {
	fakeSessionService
}

func (f *rawOutputService) Exec(context.Context, string, string, int) (executor.ExecutionResult, error) {
	return executor.ExecutionResult{Stdout: "\xff\xfe binary", Stderr: "warn\n", ExitCode: 3}, nil
}

// Output that is not valid UTF-8 crosses the call unchanged.
func TestSandboxGRPCExecKeepsOutputBytes(t *testing.T) {
	client := sandboxClient(t, NewServer(&rawOutputService{}, testWorkerToken))

	executed, err := client.ExecCommand(withToken(), &workerv1.ExecCommandRequest{SandboxId: "sandbox-1", Command: []byte("cat blob")})
	if err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	result := executed.GetResult()
	if !bytes.Equal(result.GetStdout(), []byte("\xff\xfe binary")) || string(result.GetStderr()) != "warn\n" || result.GetExitCode() != 3 {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestSandboxGRPCActiveOnlyExecOfPausedSandboxIsNotActive(t *testing.T) {
	service := &optionsSessionService{optionsErr: session.ErrNotActive}
	client := sandboxClient(t, NewServer(service, testWorkerToken))

	_, err := client.ExecCommand(withToken(), &workerv1.ExecCommandRequest{SandboxId: "sandbox-1", Command: []byte("ls"), ActiveOnly: true})
	reason, _ := errorReason(err)
	if status.Code(err) != codes.FailedPrecondition || reason != workerv1.WorkerErrorReason_WORKER_ERROR_REASON_SANDBOX_NOT_ACTIVE {
		t.Fatalf("code = %v reason = %v (%v)", status.Code(err), reason, err)
	}
	if len(service.options) != 1 || !service.options[0].ActiveOnly {
		t.Fatalf("exec options = %+v", service.options)
	}
}

func TestSandboxGRPCLostSandboxCarriesReason(t *testing.T) {
	client := sandboxClient(t, NewServer(&lostSessionService{reason: "VM crashed (out of memory)"}, testWorkerToken))

	for name, call := range map[string]func() error{
		"pause": func() error {
			_, err := client.PauseSandbox(withToken(), &workerv1.PauseSandboxRequest{SandboxId: "sandbox-1"})
			return err
		},
		"resume": func() error {
			_, err := client.ResumeSandbox(withToken(), &workerv1.ResumeSandboxRequest{SandboxId: "sandbox-1"})
			return err
		},
	} {
		reason, lostReason := errorReason(call())
		if reason != workerv1.WorkerErrorReason_WORKER_ERROR_REASON_SANDBOX_LOST || lostReason != "VM crashed (out of memory)" {
			t.Fatalf("%s: reason = %v lost reason = %q", name, reason, lostReason)
		}
	}
}

// destroyRecorder records each destroy and the exit reason it carried.
type destroyRecorder struct {
	fakeSessionService
	destroyed  []string
	exitReason string
	err        error
}

func (f *destroyRecorder) Destroy(ctx context.Context, sandboxID string) error {
	f.destroyed = append(f.destroyed, sandboxID)
	f.exitReason = exitreason.From(ctx)
	return f.err
}

// A destroyed or already gone sandbox frees its reservation; one whose VM
// could not be destroyed keeps it.
func TestSandboxGRPCDestroyCarriesExitReasonAndReleasesReservation(t *testing.T) {
	for name, test := range map[string]struct {
		serviceErr   error
		wantCode     codes.Code
		wantReleased bool
	}{
		"destroyed":        {wantCode: codes.OK, wantReleased: true},
		"already gone":     {serviceErr: fmt.Errorf("session sandbox-1 %w", session.ErrNotFound), wantCode: codes.NotFound, wantReleased: true},
		"VM still running": {serviceErr: errors.New("failed to destroy VM: timeout"), wantCode: codes.Internal},
	} {
		t.Run(name, func(t *testing.T) {
			admission := NewAdmission(4, 4096, 10, 4, 1, 1)
			if err := admission.ReserveCreate(plane.CreateRequest{SandboxID: "sandbox-1", VCPUs: 1, MemoryMB: 128, DiskGB: 1}); err != nil {
				t.Fatal(err)
			}
			service := &destroyRecorder{err: test.serviceErr}
			client := sandboxClient(t, NewServerWithAdmission(service, testWorkerToken, admission))

			_, err := client.DestroySandbox(withToken(), &workerv1.DestroySandboxRequest{SandboxId: "sandbox-1", ExitReason: exitreason.Deleted})
			if status.Code(err) != test.wantCode {
				t.Fatalf("code = %v, want %v (%v)", status.Code(err), test.wantCode, err)
			}
			if reason, _ := errorReason(err); test.wantCode == codes.NotFound && reason != workerv1.WorkerErrorReason_WORKER_ERROR_REASON_SANDBOX_NOT_FOUND {
				t.Fatalf("not found reason = %v", reason)
			}
			if service.exitReason != exitreason.Deleted {
				t.Fatalf("exit reason = %q", service.exitReason)
			}
			if released := admission.Capacity().ReservedSandboxes == 0; released != test.wantReleased {
				t.Fatalf("reservation released = %v, want %v", released, test.wantReleased)
			}
		})
	}
}

func TestSandboxGRPCDestroyRejectsAnUnknownExitReason(t *testing.T) {
	service := &destroyRecorder{}
	client := sandboxClient(t, NewServer(service, testWorkerToken))

	_, err := client.DestroySandbox(withToken(), &workerv1.DestroySandboxRequest{SandboxId: "sandbox-1", ExitReason: "because"})
	if status.Code(err) != codes.InvalidArgument || len(service.destroyed) != 0 {
		t.Fatalf("code = %v, destroyed %v", status.Code(err), service.destroyed)
	}
}

func TestSandboxGRPCRequiresASandboxID(t *testing.T) {
	service := &fakeSessionService{}
	client := sandboxClient(t, NewServer(service, testWorkerToken))

	_, createErr := client.CreateSandbox(withToken(), &workerv1.CreateSandboxRequest{Image: "alpine"})
	_, execErr := client.ExecCommand(withToken(), &workerv1.ExecCommandRequest{Command: []byte("ls")})
	if status.Code(createErr) != codes.InvalidArgument || status.Code(execErr) != codes.InvalidArgument || service.createdID != "" {
		t.Fatalf("create = %v, exec = %v, created %q", createErr, execErr, service.createdID)
	}
}

// A plain command runs as a plain exec; options (not resuming, not activity,
// not logged) take the options path, with each option passed on.
func TestSandboxGRPCExecTakesTheOptionsPathOnlyWhenAsked(t *testing.T) {
	service := &optionsSessionService{}
	client := sandboxClient(t, NewServer(service, testWorkerToken))

	plain, err := client.ExecCommand(withToken(), &workerv1.ExecCommandRequest{SandboxId: "sandbox-1", Command: []byte("ls")})
	if err != nil || string(plain.GetResult().GetStdout()) != "plain\n" {
		t.Fatalf("plain exec = %v, %v", plain, err)
	}
	quiet, err := client.ExecCommand(withToken(), &workerv1.ExecCommandRequest{SandboxId: "sandbox-1", Command: []byte("cat f"), Passive: true, Quiet: true})
	if err != nil || string(quiet.GetResult().GetStdout()) != "options\n" {
		t.Fatalf("options exec = %v, %v", quiet, err)
	}
	if service.plainExecs != 1 || len(service.options) != 1 || service.options[0] != (session.ExecOptions{Passive: true, Quiet: true}) {
		t.Fatalf("plain execs = %d, options = %+v", service.plainExecs, service.options)
	}
}

func TestSandboxGRPCExecOptionsNeedAWorkerThatSupportsThem(t *testing.T) {
	client := sandboxClient(t, NewServer(&fakeSessionService{}, testWorkerToken))

	_, err := client.ExecCommand(withToken(), &workerv1.ExecCommandRequest{SandboxId: "sandbox-1", Command: []byte("ls"), Quiet: true})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("code = %v, want Unimplemented", status.Code(err))
	}
}

// runRecorder records the code it runs.
type runRecorder struct {
	fakeSessionService
	code, language string
	timeoutS       int
}

func (f *runRecorder) Execute(_ context.Context, _, code, language string, timeoutS int) (executor.ExecutionResult, error) {
	f.code, f.language, f.timeoutS = code, language, timeoutS
	return executor.ExecutionResult{Stdout: "2\n", Duration: 0.5}, nil
}

func TestSandboxGRPCRunCode(t *testing.T) {
	service := &runRecorder{}
	client := sandboxClient(t, NewServer(service, testWorkerToken))

	ran, err := client.RunCode(withToken(), &workerv1.RunCodeRequest{SandboxId: "sandbox-1", Code: []byte("print(1+1)"), Language: "python", TimeoutS: 9})
	if err != nil {
		t.Fatal(err)
	}
	if service.code != "print(1+1)" || service.language != "python" || service.timeoutS != 9 {
		t.Fatalf("ran %q in %q for %ds", service.code, service.language, service.timeoutS)
	}
	if string(ran.GetResult().GetStdout()) != "2\n" || ran.GetResult().GetDuration() != 0.5 {
		t.Fatalf("result = %+v", ran.GetResult())
	}
}

// resumeFailing fails every resume after admission let it through.
type resumeFailing struct {
	fakeSessionService
}

func (f *resumeFailing) Resume(context.Context, string) error {
	return errors.New("restore snapshot: disk full")
}

// A pause frees the sandbox's compute; a resume takes it back only if it fits,
// and a resume that fails leaves the sandbox paused, not holding compute.
func TestSandboxGRPCPauseAndResumeKeepReservationsRight(t *testing.T) {
	admission := NewAdmission(1, 128, 10, 2, 1, 1)
	if err := admission.ReserveCreate(plane.CreateRequest{SandboxID: "sandbox-1", VCPUs: 1, MemoryMB: 128, DiskGB: 1}); err != nil {
		t.Fatal(err)
	}
	held := &resumeFailing{fakeSessionService{session: &session.Session{ID: "sandbox-1", State: session.StatePaused}}}
	client := sandboxClient(t, NewServerWithAdmission(held, testWorkerToken, admission))

	if _, err := client.PauseSandbox(withToken(), &workerv1.PauseSandboxRequest{SandboxId: "sandbox-1"}); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if reserved := admission.Capacity().ReservedVCPUs; reserved != 0 {
		t.Fatalf("paused sandbox still reserves %d vCPUs", reserved)
	}

	if err := admission.ReserveCreate(plane.CreateRequest{SandboxID: "other", VCPUs: 1, MemoryMB: 128, DiskGB: 1}); err != nil {
		t.Fatal(err)
	}
	_, err := client.ResumeSandbox(withToken(), &workerv1.ResumeSandboxRequest{SandboxId: "sandbox-1"})
	if reason, _ := errorReason(err); reason != workerv1.WorkerErrorReason_WORKER_ERROR_REASON_NO_CAPACITY {
		t.Fatalf("resume on a full worker = %v, want NO_CAPACITY", err)
	}

	admission.Release("other")
	_, err = client.ResumeSandbox(withToken(), &workerv1.ResumeSandboxRequest{SandboxId: "sandbox-1"})
	if status.Code(err) != codes.Internal {
		t.Fatalf("failed resume = %v, want Internal", err)
	}
	if reserved := admission.Capacity().ReservedVCPUs; reserved != 0 {
		t.Fatalf("a failed resume left %d vCPUs reserved", reserved)
	}
}

func TestSandboxGRPCStartIDEWithoutIDEIsUnimplemented(t *testing.T) {
	client := sandboxClient(t, NewServer(&fakeSessionService{}, testWorkerToken))

	_, err := client.StartIDE(withToken(), &workerv1.StartIDERequest{SandboxId: "sandbox-1"})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("code = %v, want Unimplemented", status.Code(err))
	}
}

// slotSessionService binds grants to a sandbox's network slot: slot -1 is a
// sandbox that is not running, missing one the worker does not hold.
type slotSessionService struct {
	fakeSessionService
	slot    int
	missing bool
}

func (s *slotSessionService) BindSlotGrant(id string, bind func(int) error) error {
	if s.missing {
		return fmt.Errorf("session %s %w", id, session.ErrNotFound)
	}
	if s.slot < 0 {
		return fmt.Errorf("session %s is not active", id)
	}
	return bind(s.slot)
}

// A git grant binds to the sandbox's live slot and the token never leaves the
// worker, neither in a response nor in an error.
func TestSandboxGRPCGitAccess(t *testing.T) {
	const token = "ghs_secret_token"
	valid := &workerv1.GrantGitAccessRequest{
		SandboxId: "sandbox-1", Repository: "acme/widgets", Token: token,
		ExpiresAt: timestamppb.New(time.Now().Add(time.Hour).Truncate(time.Second)),
	}
	expired := &workerv1.GrantGitAccessRequest{
		SandboxId: "sandbox-1", Repository: "acme/widgets", Token: token,
		ExpiresAt: timestamppb.New(time.Now().Add(-time.Minute)),
	}
	noExpiry := &workerv1.GrantGitAccessRequest{SandboxId: "sandbox-1", Repository: "acme/widgets", Token: token}
	for name, test := range map[string]struct {
		service    session.Service
		proxy      *recordingGitProxy
		request    *workerv1.GrantGitAccessRequest
		wantCode   codes.Code
		wantReason workerv1.WorkerErrorReason
	}{
		"granted":         {service: &slotSessionService{slot: 7}, proxy: &recordingGitProxy{}, request: valid, wantCode: codes.OK},
		"expired grant":   {service: &slotSessionService{slot: 7}, proxy: &recordingGitProxy{}, request: expired, wantCode: codes.InvalidArgument},
		"no expiry":       {service: &slotSessionService{slot: 7}, proxy: &recordingGitProxy{}, request: noExpiry, wantCode: codes.InvalidArgument},
		"unknown sandbox": {service: &slotSessionService{missing: true}, proxy: &recordingGitProxy{}, request: valid, wantCode: codes.NotFound, wantReason: workerv1.WorkerErrorReason_WORKER_ERROR_REASON_SANDBOX_NOT_FOUND},
		"sandbox paused":  {service: &slotSessionService{slot: -1}, proxy: &recordingGitProxy{}, request: valid, wantCode: codes.FailedPrecondition, wantReason: workerv1.WorkerErrorReason_WORKER_ERROR_REASON_SANDBOX_NOT_ACTIVE},
		"proxy failed":    {service: &slotSessionService{slot: 7}, proxy: &recordingGitProxy{listenEr: errors.New("netns fc-ns-7 gone")}, request: valid, wantCode: codes.Internal},
		"no git proxy":    {service: &slotSessionService{slot: 7}, request: valid, wantCode: codes.Unimplemented},
		"no slot binding": {service: &fakeSessionService{}, proxy: &recordingGitProxy{}, request: valid, wantCode: codes.Unimplemented},
	} {
		t.Run(name, func(t *testing.T) {
			ops := NewServer(test.service, testWorkerToken)
			if test.proxy != nil {
				ops.git = test.proxy
			}
			client := sandboxClient(t, ops)

			granted, err := client.GrantGitAccess(withToken(), test.request)
			if status.Code(err) != test.wantCode {
				t.Fatalf("code = %v, want %v (%v)", status.Code(err), test.wantCode, err)
			}
			if reason, _ := errorReason(err); reason != test.wantReason {
				t.Fatalf("reason = %v, want %v", reason, test.wantReason)
			}
			if strings.Contains(status.Convert(err).Message(), token) || strings.Contains(status.Convert(err).Message(), "netns") {
				t.Fatalf("error leaks worker details: %v", err)
			}
			if test.wantCode != codes.OK {
				if test.proxy != nil && len(test.proxy.bound) != 0 {
					t.Fatalf("bound %v despite the error", test.proxy.bound)
				}
				return
			}
			if granted.GetRemoteUrl() != "http://172.16.0.1:7080/acme/widgets.git" || !granted.GetExpiresAt().AsTime().Equal(test.request.GetExpiresAt().AsTime()) {
				t.Fatalf("granted = %+v", granted)
			}
			if test.proxy.slot != 7 || test.proxy.grant.Token != token {
				t.Fatalf("proxy bound slot %d with token %q", test.proxy.slot, test.proxy.grant.Token)
			}
			if _, err := client.RevokeGitAccess(withToken(), &workerv1.RevokeGitAccessRequest{SandboxId: "sandbox-1"}); err != nil || len(test.proxy.unbound) != 1 {
				t.Fatalf("revoke = %v, unbound %v", err, test.proxy.unbound)
			}
		})
	}
}

func TestSandboxGRPCModelAccess(t *testing.T) {
	token := strings.Repeat("a", 40)
	proxy := &recordingModelProxy{}
	ops := NewServer(&slotSessionService{slot: 7}, testWorkerToken)
	ops.model = proxy
	client := sandboxClient(t, ops)

	expires := time.Now().Add(time.Hour).Truncate(time.Second)
	granted, err := client.GrantModelAccess(withToken(), &workerv1.GrantModelAccessRequest{
		SandboxId: "sandbox-1", Provider: "anthropic", Model: "claude-opus-5-5", Token: token,
		ExpiresAt: timestamppb.New(expires),
	})
	if err != nil {
		t.Fatal(err)
	}
	if granted.GetBaseUrl() != "http://172.16.0.1:7081" || !granted.GetExpiresAt().AsTime().Equal(expires) {
		t.Fatalf("granted = %+v", granted)
	}
	if proxy.slot != 7 || proxy.grant.Token != token || len(proxy.bound) != 1 {
		t.Fatalf("proxy bound slot %d, %d grants", proxy.slot, len(proxy.bound))
	}
	if _, err := client.RevokeModelAccess(withToken(), &workerv1.RevokeModelAccessRequest{SandboxId: "sandbox-1"}); err != nil || len(proxy.unbound) != 1 {
		t.Fatalf("revoke = %v, unbound %v", err, proxy.unbound)
	}

	noProxy := sandboxClient(t, NewServer(&slotSessionService{slot: 7}, testWorkerToken))
	_, err = noProxy.GrantModelAccess(withToken(), &workerv1.GrantModelAccessRequest{SandboxId: "sandbox-1", Token: token, ExpiresAt: timestamppb.New(expires)})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("without a model proxy: code = %v, want Unimplemented", status.Code(err))
	}
}

// A resume of a sandbox the worker does not hold is not found, not a
// reservation conflict.
func TestSandboxGRPCResumeOfAnUnknownSandboxIsNotFound(t *testing.T) {
	client := sandboxClient(t, NewServerWithAdmission(&fakeSessionService{}, testWorkerToken, NewAdmission(4, 4096, 10, 4, 1, 1)))
	_, err := client.ResumeSandbox(withToken(), &workerv1.ResumeSandboxRequest{SandboxId: "sandbox-9"})
	reason, _ := errorReason(err)
	if status.Code(err) != codes.NotFound || reason != workerv1.WorkerErrorReason_WORKER_ERROR_REASON_SANDBOX_NOT_FOUND {
		t.Fatalf("err = %v, want not found", err)
	}
}
