package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/wake"
	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
)

// While a stopped worker starts, a create or resume answers 503
// worker_starting with Retry-After; plain no capacity stays no_capacity.
func TestWorkerStartingAnswer(t *testing.T) {
	starting := fmt.Errorf("%w: %w", wake.ErrWorkerStarting, orchestrator.ErrNoCapacity)
	for _, tc := range []struct {
		err        error
		code       string
		retryAfter string
	}{
		{starting, "worker_starting", "180"},
		{orchestrator.ErrNoCapacity, "no_capacity", ""},
	} {
		rec := httptest.NewRecorder()
		writeSandboxCallError(rec, "req-1", "sb-1", tc.err)
		var body APIError
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusServiceUnavailable || body.Code != tc.code || rec.Header().Get("Retry-After") != tc.retryAfter {
			t.Fatalf("%v: status %d, code %q, Retry-After %q; want 503 %q %q",
				tc.err, rec.Code, body.Code, rec.Header().Get("Retry-After"), tc.code, tc.retryAfter)
		}
	}
}
