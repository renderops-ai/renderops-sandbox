package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/handler"
	"github.com/renderops-ai/renderops-sandbox/db/platform"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// GET /session/{id} expires_at is when the sandbox next changes on its own:
// active, when it idle-pauses; paused, when it is deleted (7 days after it
// paused, whatever its idle timeout).
func TestSessionExpiresAt(t *testing.T) {
	lastUsed := time.Date(2027, 1, 1, 18, 22, 18, 0, time.UTC)
	pausedAt := time.Date(2027, 1, 1, 18, 22, 19, 0, time.UTC)
	sessions := &fakeSessionService{sessions: map[string]*plane.SessionInfo{
		"active-1": {ID: "active-1", UserID: "tenant-1", Image: "alpine", State: plane.StateActive,
			CreatedAt: lastUsed, LastUsed: lastUsed, IdleTimeout: 10 * time.Minute},
		"paused-1": {ID: "paused-1", UserID: "tenant-1", Image: "alpine", State: plane.StatePaused,
			CreatedAt: lastUsed, LastUsed: lastUsed, IdleTimeout: 10 * time.Minute, PausedAt: pausedAt},
	}}
	server := newTestServer(t, testDeps{
		resolver: &fakePlatformService{
			record: platform.KeyRecord{ID: "key-1", UserID: "tenant-1", IsActive: true, BalanceUSD: 10},
		},
		sessionSvc: sessions,
	})

	for id, want := range map[string]string{
		"active-1": "2027-01-01T18:32:18Z",
		"paused-1": "2027-01-08T18:22:19Z",
	} {
		req := httptest.NewRequest(http.MethodGet, "/session/"+id, nil)
		req.Header.Set("Authorization", "Bearer ro_live_test-key")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: expected 200, got %d: %s", id, rec.Code, rec.Body.String())
		}
		var response handler.SessionInfoResponse
		if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
			t.Fatal(err)
		}
		if response.Session == nil || response.Session.ExpiresAt != want {
			t.Fatalf("GET %s: expires_at = %+v, want %s", id, response.Session, want)
		}
	}
}
