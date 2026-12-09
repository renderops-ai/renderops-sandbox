package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/wake"
	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// writeSandboxCallError answers a run, exec, pause or resume that failed, with
// the API's JSON error. An outcome the caller can act on says so, and only a
// failure that can pass (unreachable, timed out, busy, no capacity) says to
// retry. The cause (worker or orchestrator internals) stays in the caller's
// log.
func writeSandboxCallError(w http.ResponseWriter, requestID, sessionID string, err error) {
	if writeIfLost(w, requestID, sessionID, err) {
		return
	}
	switch {
	case errors.Is(err, plane.ErrSandboxNotFound), errors.Is(err, orchestrator.ErrSandboxNotFound):
		writeTerminalError(w, http.StatusNotFound, "sandbox_not_found", "this sandbox is no longer running; create a new one", requestID)
	case errors.Is(err, plane.ErrSandboxNotActive), errors.Is(err, orchestrator.ErrInvalidState):
		writeTerminalError(w, http.StatusConflict, "sandbox_not_active", "the sandbox is not in a state that allows this right now", requestID)
	case errors.Is(err, plane.ErrInsufficientBalance):
		writeTerminalError(w, http.StatusPaymentRequired, "insufficient_balance", "your balance is $0; add credits to resume this sandbox", requestID)
	case errors.Is(err, orchestrator.ErrSandboxLimit):
		writeSandboxLimit(w, requestID, 0)
	case errors.Is(err, wake.ErrWorkerStarting):
		writeWorkerStarting(w, requestID)
	case errors.Is(err, orchestrator.ErrNoCapacity), errors.Is(err, plane.ErrNoCapacity):
		writeTerminalError(w, http.StatusServiceUnavailable, "no_capacity", "no capacity for this sandbox right now; retry shortly", requestID)
	case errors.Is(err, orchestrator.ErrPlacementBusy):
		writeTerminalError(w, http.StatusServiceUnavailable, "scheduler_busy", "the scheduler is busy; retry shortly", requestID)
	case errors.Is(err, plane.ErrUnreachable), errors.Is(err, context.DeadlineExceeded):
		writeTerminalError(w, http.StatusServiceUnavailable, "sandbox_unavailable", "the sandbox could not be reached; retry the request", requestID)
	default:
		writeTerminalError(w, http.StatusInternalServerError, "sandbox_operation_failed", "the sandbox could not complete the request", requestID)
	}
}

// writeWorkerStarting answers a create or resume that found no capacity while
// a stopped worker is being started (internal/wake): 503 worker_starting with
// Retry-After, since the same request works once the worker is up.
func writeWorkerStarting(w http.ResponseWriter, requestID string) {
	w.Header().Set("Retry-After", strconv.Itoa(int(wake.RetryAfter.Seconds())))
	writeTerminalError(w, http.StatusServiceUnavailable, "worker_starting",
		"a sandbox server is starting; retry in about 3 minutes", requestID)
}

// writeSandboxLimit answers a create or resume refused because the owner
// already runs as many sandboxes as its limit allows (limit, when known).
// Retrying doesn't help until one of them is paused or deleted, so the
// message doesn't say to retry.
func writeSandboxLimit(w http.ResponseWriter, requestID string, limit int) {
	message := "you have reached your limit of running sandboxes; pause or delete one first"
	if limit > 0 {
		message = fmt.Sprintf("you have reached your limit of %d running sandboxes; pause or delete one first", limit)
	}
	writeTerminalError(w, http.StatusTooManyRequests, "sandbox_limit_reached", message, requestID)
}
