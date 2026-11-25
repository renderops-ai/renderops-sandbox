package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/db/billing"
	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// A failed command says what the caller can act on, with the API's JSON error
// and code, never the worker's or orchestrator's internals; only a failure
// that can pass says to retry.
func TestFailedExecSaysWhatHappenedWithoutInternals(t *testing.T) {
	svc := newFakeSessionService()
	svc.sessions["sandbox-1"] = &plane.SessionInfo{ID: "sandbox-1", UserID: "tenant-1", BillingModel: billing.PAYG}
	server := newTestServer(t, testDeps{sessionSvc: svc})
	exec := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/session/sandbox-1/exec", bytes.NewBufferString(`{"command":"ls"}`))
		req.Header.Set("Authorization", "Bearer ro_live_test-key")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}

	for name, test := range map[string]struct {
		err      error
		status   int
		code     string
		retrying bool
	}{
		"worker lost track":     {err: fmt.Errorf("%w: its VM was reclaimed", plane.ErrSandboxNotFound), status: http.StatusNotFound, code: "sandbox_not_found"},
		"no placement":          {err: fmt.Errorf("%w: sandbox has no placement", orchestrator.ErrSandboxNotFound), status: http.StatusNotFound, code: "sandbox_not_found"},
		"paused meanwhile":      {err: fmt.Errorf("%w: session sandbox-1 is paused", plane.ErrSandboxNotActive), status: http.StatusConflict, code: "sandbox_not_active"},
		"no capacity to resume": {err: fmt.Errorf("%w: worker-1", orchestrator.ErrNoCapacity), status: http.StatusServiceUnavailable, code: "no_capacity", retrying: true},
		"scheduler busy":        {err: fmt.Errorf("%w: contended", orchestrator.ErrPlacementBusy), status: http.StatusServiceUnavailable, code: "scheduler_busy", retrying: true},
		"running limit":         {err: fmt.Errorf("resume paused sandbox: %w", orchestrator.ErrSandboxLimit), status: http.StatusTooManyRequests, code: "sandbox_limit_reached"},
		"no credit to resume":   {err: fmt.Errorf("resume paused sandbox: %w", plane.ErrInsufficientBalance), status: http.StatusPaymentRequired, code: "insufficient_balance"},
		"orchestrator unreachable": {
			err:    fmt.Errorf("resolve sandbox worker: orchestrator %w: dial tcp 10.0.0.180:8090: connect: connection refused", plane.ErrUnreachable),
			status: http.StatusServiceUnavailable, code: "sandbox_unavailable", retrying: true,
		},
		"timed out": {err: fmt.Errorf("agent call: %w", context.DeadlineExceeded), status: http.StatusServiceUnavailable, code: "sandbox_unavailable", retrying: true},
		"anything else": {
			err:    errors.New("agent Internal: guest response too large (dial tcp 10.0.2.146:9876)"),
			status: http.StatusInternalServerError, code: "sandbox_operation_failed",
		},
	} {
		svc.execErr = test.err
		rec := exec()
		var body struct {
			Code, Message string
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: body %q is not the JSON error: %v", name, rec.Body.String(), err)
		}
		if rec.Code != test.status || body.Code != test.code {
			t.Errorf("%s: %d %q, want %d %q", name, rec.Code, body.Code, test.status, test.code)
		}
		if strings.Contains(body.Message, "retry") != test.retrying {
			t.Errorf("%s: message %q, retry advised = %v", name, body.Message, test.retrying)
		}
		if raw := rec.Body.String(); strings.Contains(raw, "10.0.") || strings.Contains(raw, "dial tcp") || strings.Contains(raw, "orchestrator") {
			t.Errorf("%s: body leaks internals: %q", name, raw)
		}
	}
}
