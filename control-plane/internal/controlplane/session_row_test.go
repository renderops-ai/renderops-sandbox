package controlplane

import (
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/db/platform"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// A paused row's pause time and paused retention reach the session (the
// API's expires_at counts the deletion from them); an active row has no
// pause time, and a row without a retention keeps 0 (the default).
func TestSessionFromRowCarriesThePauseTime(t *testing.T) {
	pausedAt := time.Date(2027, 1, 1, 18, 22, 19, 0, time.UTC)
	keepMs := int64(3600000)
	paused, ok := sessionFromRow(platform.SandboxRef{ID: "sandbox-1", State: "paused", PausedAt: &pausedAt, PausedRetentionMs: &keepMs})
	if !ok || paused.State != plane.StatePaused || !paused.PausedAt.Equal(pausedAt) || paused.PausedRetention != time.Hour {
		t.Fatalf("paused row = %+v, %v; want paused at %v, kept 1h", paused, ok, pausedAt)
	}
	active, ok := sessionFromRow(platform.SandboxRef{ID: "sandbox-2", State: "active"})
	if !ok || active.State != plane.StateActive || !active.PausedAt.IsZero() || active.PausedRetention != 0 {
		t.Fatalf("active row = %+v, %v; want active with no pause time", active, ok)
	}
	if _, ok := sessionFromRow(platform.SandboxRef{ID: "sandbox-3", State: "destroyed"}); ok {
		t.Fatal("a destroyed row reads as a session")
	}
}
