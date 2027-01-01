package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/executor"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/gitproxy"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/modelproxy"
	"github.com/renderops-ai/renderops-sandbox/worker/internal/session"
)

// The worker's sandbox operations, free of any transport: each takes and
// returns plane types, and fails with an error the transport maps to its own
// status (sandboxStatus for gRPC). Besides the plane errors (ErrNoCapacity,
// ErrSandboxNotActive, *LostError) and session.ErrNotFound, they fail with:
var (
	errReservationConflict = errors.New("reservation conflict")
	errInvalidRequest      = errors.New("invalid request")
	errUnsupported         = errors.New("not supported by this worker")
)

// sizeServer reports whether the session service has a VM pool for an image
// at a size (session.Manager).
type sizeServer interface {
	Serves(image string, vcpus, memoryMB, diskGB int) bool
}

// optionsExecer runs a command with exec options (session.Manager).
type optionsExecer interface {
	ExecWithOptions(ctx context.Context, sessionID, command string, timeoutSec int, opts session.ExecOptions) (executor.ExecutionResult, error)
}

// lostReasoner reports why a sandbox was lost (session.Manager).
type lostReasoner interface {
	LostReason(sessionID string) (string, bool)
}

// adopter takes over sandboxes from durable checkpoints and drops stale local
// copies of ones that moved (session.Manager).
type adopter interface {
	Adopt(ctx context.Context, sessionID string, adoption plane.Adoption) error
	Release(sessionID string) error
}

func (s *Server) createSandbox(ctx context.Context, req plane.CreateRequest) (plane.CreateResponse, error) {
	// A draining worker has no capacity for new sandboxes: the orchestrator
	// then places the sandbox on another worker instead of failing it.
	if s.draining.Load() {
		return plane.CreateResponse{}, fmt.Errorf("%w: worker is draining", plane.ErrNoCapacity)
	}
	// A size this worker has no pool for (WORKER_AGENT_SIZES, or its template
	// failed) is no capacity here: the orchestrator then tries another worker.
	if pools, ok := s.svc.(sizeServer); ok && !pools.Serves(req.Image, req.VCPUs, req.MemoryMB, req.DiskGB) {
		return plane.CreateResponse{}, fmt.Errorf("%w: this worker does not serve image %q at %dvcpu/%dMB/%dGB",
			plane.ErrNoCapacity, req.Image, req.VCPUs, req.MemoryMB, req.DiskGB)
	}
	if s.admission != nil {
		if err := s.admission.ReserveCreate(req); err != nil {
			return plane.CreateResponse{}, reservationError(err)
		}
	}
	sess, err := s.svc.CreateWithID(ctx, req.SandboxID, req.UserID, req.BillingModel, req.Image,
		req.Env,
		req.VCPUs, req.MemoryMB, req.DiskGB, req.Internet,
		secs(req.IdleTimeoutS), secs(req.MaxLifetimeS), secs(req.PausedRetentionS))
	if err != nil {
		if s.admission != nil {
			s.admission.Release(req.SandboxID)
		}
		return plane.CreateResponse{}, fmt.Errorf("create sandbox: %w", err)
	}
	return plane.CreateResponse{
		SandboxID: sess.ID, State: string(sess.State),
		Image: sess.Image,
		VCPUs: sess.VCPUs, MemoryMB: sess.MemoryMB, DiskGB: sess.DiskGB,
	}, nil
}

func (s *Server) runCode(ctx context.Context, sandboxID string, req plane.RunRequest) (plane.ExecResult, error) {
	res, err := s.svc.Execute(ctx, sandboxID, req.Code, req.Language, req.TimeoutS)
	if err != nil {
		return plane.ExecResult{}, err
	}
	return plane.ExecResult(res), nil
}

// execCommand runs a command. One that must not resume a paused sandbox, must
// not count as activity (the dashboard's files API) or must keep its output out
// of the sandbox's log stream (platform-internal commands) takes the options
// path.
func (s *Server) execCommand(ctx context.Context, sandboxID string, req plane.ExecRequest) (plane.ExecResult, error) {
	if !req.ActiveOnly && !req.Passive && !req.Quiet {
		res, err := s.svc.Exec(ctx, sandboxID, req.Command, req.TimeoutS)
		if err != nil {
			return plane.ExecResult{}, err
		}
		return plane.ExecResult(res), nil
	}
	execer, ok := s.svc.(optionsExecer)
	if !ok {
		return plane.ExecResult{}, fmt.Errorf("%w: worker cannot run commands with exec options", errUnsupported)
	}
	res, err := execer.ExecWithOptions(ctx, sandboxID, req.Command, req.TimeoutS, session.ExecOptions{
		ActiveOnly: req.ActiveOnly,
		Passive:    req.Passive,
		Quiet:      req.Quiet,
	})
	if errors.Is(err, session.ErrNotActive) {
		return plane.ExecResult{}, fmt.Errorf("%w: %w", plane.ErrSandboxNotActive, err)
	}
	if err != nil {
		return plane.ExecResult{}, err
	}
	return plane.ExecResult(res), nil
}

func (s *Server) pauseSandbox(ctx context.Context, sandboxID string) error {
	// Finish even if the caller goes away: a pause cancelled halfway would
	// leave the sandbox neither running nor checkpointed.
	if err := s.svc.Pause(context.WithoutCancel(ctx), sandboxID); err != nil {
		return err
	}
	if s.admission != nil {
		s.admission.MarkPaused(sandboxID)
	}
	return nil
}

// adoptSandbox resumes a sandbox with what the database knows about it, so a
// worker that doesn't hold it adopts it from its durable checkpoint. When it
// is moving here from another worker (FromWorkerID), a local copy this worker
// still holds from an earlier stay is stale: it is dropped for the checkpoint.
func (s *Server) adoptSandbox(ctx context.Context, sandboxID string, adoption plane.Adoption) error {
	adopt, ok := s.svc.(adopter)
	if !ok {
		return s.resumeSandbox(ctx, sandboxID)
	}
	// Two resumes of a sandbox being adopted: the second waits, then finds it
	// held and resumes it (a no-op when the first succeeded).
	unlock := s.adopting.lock(sandboxID)
	defer unlock()
	_, held := s.svc.GetSession(sandboxID)
	if held && adoption.FromWorkerID != "" {
		if err := adopt.Release(sandboxID); err != nil {
			return fmt.Errorf("drop stale local copy: %w", err)
		}
		if s.admission != nil {
			s.admission.Release(sandboxID)
		}
		held = false
	}
	if held {
		return s.resumeSandbox(ctx, sandboxID)
	}
	// A sandbox this worker lost stays lost: its checkpoint predates the loss.
	if adoption.FromWorkerID == "" {
		if lost, ok := s.svc.(lostReasoner); ok {
			if reason, isLost := lost.LostReason(sandboxID); isLost {
				return &plane.LostError{Reason: reason}
			}
		}
	}
	if s.draining.Load() {
		return fmt.Errorf("%w: worker is draining", plane.ErrNoCapacity)
	}
	if s.admission != nil {
		if err := s.admission.ReserveCreate(plane.CreateRequest{
			SandboxID: sandboxID, UserID: adoption.UserID, Image: adoption.Image,
			BillingModel: adoption.BillingModel, VCPUs: adoption.VCPUs,
			MemoryMB: adoption.MemoryMB, DiskGB: adoption.DiskGB,
		}); err != nil {
			return reservationError(err)
		}
	}
	// Like resume: an adoption cancelled halfway leaves a half-restored VM.
	if err := adopt.Adopt(context.WithoutCancel(ctx), sandboxID, adoption); err != nil {
		if s.admission != nil {
			if _, stillHeld := s.svc.GetSession(sandboxID); stillHeld {
				s.admission.MarkPaused(sandboxID)
			} else {
				s.admission.Release(sandboxID)
			}
		}
		return err
	}
	return nil
}

// ReleaseMoved drops the local copies of sandboxes that moved to another
// worker (the orchestrator's inventory reply). Never their checkpoints.
func (s *Server) ReleaseMoved(sandboxIDs []string) {
	adopt, ok := s.svc.(adopter)
	if !ok {
		return
	}
	for _, id := range sandboxIDs {
		if err := adopt.Release(id); err != nil {
			slog.Error("release moved sandbox failed", "sandbox_id", id, "err", err)
			continue
		}
		if s.admission != nil {
			s.admission.Release(id)
		}
	}
}

func (s *Server) resumeSandbox(ctx context.Context, sandboxID string) error {
	// A lost sandbox has no reservation left; say why instead of a conflict.
	if lost, ok := s.svc.(lostReasoner); ok {
		if reason, isLost := lost.LostReason(sandboxID); isLost {
			return &plane.LostError{Reason: reason}
		}
	}
	// Nor does one this worker does not hold: it is not found, not a conflict.
	if _, held := s.svc.GetSession(sandboxID); !held {
		return fmt.Errorf("session %s %w", sandboxID, session.ErrNotFound)
	}
	if s.admission != nil {
		if err := s.admission.ReserveResume(sandboxID); err != nil {
			return reservationError(err)
		}
	}
	// Like pause: a resume cancelled halfway leaves a half-restored VM.
	err := s.svc.Resume(context.WithoutCancel(ctx), sandboxID)
	if err != nil && s.admission != nil {
		s.admission.MarkPaused(sandboxID)
	}
	return err
}

// destroySandbox removes a sandbox; ctx carries its exit reason. A sandbox
// already gone holds no reservation either, so both outcomes release it.
func (s *Server) destroySandbox(ctx context.Context, sandboxID string) error {
	err := s.svc.Destroy(ctx, sandboxID)
	if s.admission != nil && (err == nil || errors.Is(err, session.ErrNotFound)) {
		s.admission.Release(sandboxID)
	}
	return err
}

// bindGitAccess gives the sandbox read-only fetch access to one repository
// through the worker's git proxy. The token stays on the worker.
func (s *Server) bindGitAccess(sandboxID string, req plane.GitAccessRequest) (plane.GitAccessResponse, error) {
	if s.git == nil {
		return plane.GitAccessResponse{}, fmt.Errorf("%w: worker git proxy is unavailable", errUnsupported)
	}
	grant := gitproxy.Grant{Repository: req.Repository, Token: req.Token, ExpiresAt: req.ExpiresAt}
	err := s.bindToSlot(sandboxID, func(slot int) error { return s.git.Bind(sandboxID, slot, grant) })
	switch {
	case err == nil:
		return plane.GitAccessResponse{RemoteURL: gitproxy.RemoteURL(req.Repository), ExpiresAt: req.ExpiresAt}, nil
	case errors.Is(err, gitproxy.ErrInvalidGrant):
		// Validation errors never include the token.
		return plane.GitAccessResponse{}, fmt.Errorf("%w: %w", errInvalidRequest, err)
	case isSandboxStateError(err), errors.Is(err, errUnsupported):
		return plane.GitAccessResponse{}, err
	default:
		// The proxy's own failure (its listener, the sandbox's network) is the
		// worker's business: it stays in this log, the caller gets the fact.
		slog.Error("grant git access failed", "sandbox_id", sandboxID, "err", err)
		return plane.GitAccessResponse{}, errors.New("failed to open the git proxy for this sandbox")
	}
}

func (s *Server) unbindGitAccess(sandboxID string) {
	if s.git != nil {
		s.git.Unbind(sandboxID)
	}
}

// bindModelAccess lets the sandbox call one model through the worker's model
// proxy. The grant's token is a proxy token, never a provider key.
func (s *Server) bindModelAccess(sandboxID string, req plane.ModelAccessRequest) (plane.ModelAccessResponse, error) {
	if s.model == nil {
		return plane.ModelAccessResponse{}, fmt.Errorf("%w: worker model proxy is unavailable", errUnsupported)
	}
	grant := modelproxy.Grant{Provider: req.Provider, Model: req.Model, Token: req.Token, ExpiresAt: req.ExpiresAt}
	err := s.bindToSlot(sandboxID, func(slot int) error { return s.model.Bind(sandboxID, slot, grant) })
	switch {
	case err == nil:
		return plane.ModelAccessResponse{BaseURL: modelproxy.BaseURL(), ExpiresAt: req.ExpiresAt}, nil
	case errors.Is(err, modelproxy.ErrInvalidGrant):
		// Validation errors never include the token.
		return plane.ModelAccessResponse{}, fmt.Errorf("%w: %w", errInvalidRequest, err)
	case isSandboxStateError(err), errors.Is(err, errUnsupported):
		return plane.ModelAccessResponse{}, err
	default:
		// As for git: the proxy's own failure stays in this log.
		slog.Error("grant model access failed", "sandbox_id", sandboxID, "err", err)
		return plane.ModelAccessResponse{}, errors.New("failed to open the model proxy for this sandbox")
	}
}

func (s *Server) unbindModelAccess(sandboxID string) {
	if s.model != nil {
		s.model.Unbind(sandboxID)
	}
}

// bindToSlot runs a proxy bind against the sandbox's live network slot. The
// bind's own error comes back as is; a sandbox that does not exist fails with
// session.ErrNotFound, and one that holds no slot (not running) with
// plane.ErrSandboxNotActive.
func (s *Server) bindToSlot(sandboxID string, bind func(slot int) error) error {
	binder, ok := s.svc.(gitSlotBinder)
	if !ok {
		return fmt.Errorf("%w: worker cannot bind sandbox network grants", errUnsupported)
	}
	var bindErr error
	err := binder.BindSlotGrant(sandboxID, func(slot int) error {
		bindErr = bind(slot)
		return bindErr
	})
	switch {
	case err == nil, bindErr != nil, errors.Is(err, session.ErrNotFound):
		return err
	default:
		return fmt.Errorf("%w: %w", plane.ErrSandboxNotActive, err)
	}
}

func secs(n int) time.Duration { return time.Duration(n) * time.Second }

func isSandboxStateError(err error) bool {
	return errors.Is(err, session.ErrNotFound) || errors.Is(err, plane.ErrSandboxNotActive)
}

// reservationError keeps "no capacity" (the orchestrator tries another
// worker) apart from a conflicting reservation for the same sandbox.
func reservationError(err error) error {
	if errors.Is(err, plane.ErrNoCapacity) {
		return err
	}
	return fmt.Errorf("%w: %w", errReservationConflict, err)
}
