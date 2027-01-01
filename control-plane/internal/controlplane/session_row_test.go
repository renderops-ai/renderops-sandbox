package controlplane

import (
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/db/platform"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// A paused row's pause time reaches the session (the API's expires_at counts
// the deletion from it); an active row has none.
func TestSessionFromRowCarriesThePauseTime(t *testing.T) {
	pausedAt := time.Date(2027, 1, 1, 18, 22, 19, 0, time.UTC)
	paused, ok := sessionFromRow(platform.SandboxRef{ID: "sandbox-1", State: "paused", PausedAt: &pausedAt})
	if !ok || paused.State != plane.StatePaused || !paused.PausedAt.Equal(pausedAt) {
		t.Fatalf("paused row = %+v, %v; want paused at %v", paused, ok, pausedAt)
	}
	active, ok := sessionFromRow(platform.SandboxRef{ID: "sandbox-2", State: "active"})
	if !ok || active.State != plane.StateActive || !active.PausedAt.IsZero() {
		t.Fatalf("active row = %+v, %v; want active with no pause time", active, ok)
	}
	if _, ok := sessionFromRow(platform.SandboxRef{ID: "sandbox-3", State: "destroyed"}); ok {
		t.Fatal("a destroyed row reads as a session")
	}
}
