package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/handler"
	"github.com/renderops-ai/renderops-sandbox/db/platform"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// GET /session/{id} expires_at is when the sandbox next changes on its own:
// active, when it idle-pauses; paused, when it is deleted (its paused
// retention after it paused, 30 days by default, whatever its idle timeout).
func TestSessionExpiresAt(t *testing.T) {
	lastUsed := time.Date(2027, 1, 1, 18, 22, 18, 0, time.UTC)
	pausedAt := time.Date(2027, 1, 1, 18, 22, 19, 0, time.UTC)
	sessions := &fakeSessionService{sessions: map[string]*plane.SessionInfo{
		"active-1": {ID: "active-1", UserID: "tenant-1", Image: "alpine", State: plane.StateActive,
			CreatedAt: lastUsed, LastUsed: lastUsed, IdleTimeout: 10 * time.Minute},
		"paused-1": {ID: "paused-1", UserID: "tenant-1", Image: "alpine", State: plane.StatePaused,
			CreatedAt: lastUsed, LastUsed: lastUsed, IdleTimeout: 10 * time.Minute, PausedAt: pausedAt},
		"paused-2": {ID: "paused-2", UserID: "tenant-1", Image: "alpine", State: plane.StatePaused,
			CreatedAt: lastUsed, LastUsed: lastUsed, IdleTimeout: 10 * time.Minute, PausedAt: pausedAt,
			PausedRetention: time.Hour},
	}}
	server := newTestServer(t, testDeps{
		resolver: &fakePlatformService{
			record: platform.KeyRecord{ID: "key-1", UserID: "tenant-1", IsActive: true, BalanceUSD: 10},
		},
		sessionSvc: sessions,
	})

	for id, want := range map[string]string{
		"active-1": "2027-01-01T18:32:18Z",
		"paused-1": "2027-01-31T18:22:19Z",
		"paused-2": "2027-01-01T19:22:19Z",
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

// A create's paused_retention_s reaches the sandbox: omitted or 0 is the
// default (0), 1 hour to 90 days is kept, anything else is refused before a
// sandbox starts.
func TestSessionCreatePausedRetention(t *testing.T) {
	for _, c := range []struct {
		body     string
		wantCode int
		want     time.Duration
	}{
		{`{}`, http.StatusCreated, 0},
		{`{"paused_retention_s":0}`, http.StatusCreated, 0},
		{`{"paused_retention_s":3600}`, http.StatusCreated, time.Hour},
		{`{"paused_retention_s":7776000}`, http.StatusCreated, 90 * 24 * time.Hour},
		{`{"paused_retention_s":3599}`, http.StatusBadRequest, 0},
		{`{"paused_retention_s":7776001}`, http.StatusBadRequest, 0},
		{`{"paused_retention_s":-1}`, http.StatusBadRequest, 0},
	} {
		t.Run(c.body, func(t *testing.T) {
			sessions := &fakeSessionService{sessions: map[string]*plane.SessionInfo{}}
			server := newTestServer(t, testDeps{
				resolver: &fakePlatformService{
					record: platform.KeyRecord{ID: "key-1", UserID: "tenant-1", IsActive: true, BalanceUSD: 10},
				},
				sessionSvc: sessions,
			})
			req := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(c.body))
			req.Header.Set("Authorization", "Bearer ro_live_test-key")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)

			if rec.Code != c.wantCode {
				t.Fatalf("status %d, want %d: %s", rec.Code, c.wantCode, rec.Body.String())
			}
			if c.wantCode != http.StatusCreated {
				if len(sessions.sessions) != 0 || !strings.Contains(rec.Body.String(), "invalid_request") {
					t.Fatalf("a refused create started a sandbox or has no invalid_request code: %s", rec.Body.String())
				}
				return
			}
			for _, sess := range sessions.sessions {
				if sess.PausedRetention != c.want {
					t.Fatalf("paused retention %v, want %v", sess.PausedRetention, c.want)
				}
			}
		})
	}
}
