package handler_test

import (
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

func deleteSession(server http.Handler, id string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodDelete, "/session/"+id, nil)
	req.Header.Set("Authorization", "Bearer ro_live_test-key")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	return rec
}

// A delete that failed partway left the sandbox "destroying": its owner can
// delete it again to finish it, anyone else still gets 404.
func TestDeleteRetriesASandboxStuckDestroying(t *testing.T) {
	svc := newFakeSessionService()
	svc.destroying = map[string]string{"stuck-own": "tenant-1", "stuck-foreign": "tenant-2"}
	server := newTestServer(t, testDeps{sessionSvc: svc})

	if rec := deleteSession(server, "stuck-foreign"); rec.Code != http.StatusNotFound {
		t.Fatalf("another tenant's stuck sandbox: %d %s", rec.Code, rec.Body.String())
	}
	if rec := deleteSession(server, "stuck-own"); rec.Code != http.StatusNoContent {
		t.Fatalf("own stuck sandbox: %d %s", rec.Code, rec.Body.String())
	}
	if _, still := svc.destroying["stuck-own"]; still {
		t.Fatal("the retried delete did not reach the destroy")
	}
	if _, still := svc.destroying["stuck-foreign"]; !still {
		t.Fatal("another tenant's sandbox was destroyed")
	}
}

// A delete that fails is a temporary failure (the orchestrator finishes it),
// and the answer names no worker internals; only a missing sandbox is 404.
func TestFailedDeleteIsTemporaryAndKeepsInternalsPrivate(t *testing.T) {
	svc := newFakeSessionService()
	svc.sessions["sandbox-1"] = &plane.SessionInfo{ID: "sandbox-1", UserID: "tenant-1", BillingModel: billing.PAYG}
	server := newTestServer(t, testDeps{sessionSvc: svc})

	svc.destroyErr = errors.New("orchestrator orchestration_failed: destroy sandbox on worker: agent unreachable: dial tcp 10.0.2.146:9876: connect: cannot assign requested address")
	rec := deleteSession(server, "sandbox-1")
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "10.0.2.146") || strings.Contains(rec.Body.String(), "agent") {
		t.Fatalf("failed delete: %d %q", rec.Code, rec.Body.String())
	}

	svc.destroyErr = fmt.Errorf("%w: sandbox-1", orchestrator.ErrSandboxNotFound)
	if rec := deleteSession(server, "sandbox-1"); rec.Code != http.StatusNotFound {
		t.Fatalf("delete of a sandbox gone meanwhile: %d %q", rec.Code, rec.Body.String())
	}
}
