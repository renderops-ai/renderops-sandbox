package handler

import (
	"context"
	"errors"
	"net/http"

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
