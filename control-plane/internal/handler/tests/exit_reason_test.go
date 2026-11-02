package handler_test

import (
	"github.com/renderops-ai/renderops-sandbox/db/platform"
	"github.com/renderops-ai/renderops-sandbox/shared/exitreason"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPublicDeleteCannotChooseExitCause(t *testing.T) {
	svc := newFakeSessionService()
	svc.sessions["sandbox-1"] = &plane.SessionInfo{ID: "sandbox-1", UserID: "tenant-1"}
	server := newTestServer(t, testDeps{sessionSvc: svc, resolver: &fakePlatformService{record: platform.KeyRecord{ID: "key-1", UserID: "tenant-1", IsActive: true, BalanceUSD: 10}}})
	req := httptest.NewRequest(http.MethodDelete, "/session/sandbox-1", nil)
	req.Header.Set("Authorization", "Bearer ro_live_test-key")
	// The header internal callers once used for the cause; a public caller
	// sending it, or anything else, still gets "deleted".
	req.Header.Set("X-Spawn-Exit-Reason", exitreason.MaxLifetime)
	res := httptest.NewRecorder()
	server.ServeHTTP(res, req)
	if res.Code != http.StatusNoContent || svc.destroyReason != exitreason.Deleted {
		t.Fatalf("status=%d reason=%s body=%s", res.Code, svc.destroyReason, res.Body.String())
	}
}
