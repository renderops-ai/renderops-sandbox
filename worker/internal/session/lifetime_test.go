package session

import (
	"context"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/worker/internal/firecracker"
)

// lifetimeTestManager is newLostTestManager's session with its VM dead, and a
// count of pauses that got as far as checking the VM: a pause was attempted.
func lifetimeTestManager(t *testing.T) (*Manager, *Session, *int) {
	t.Helper()
	m, sess, _ := newLostTestManager(t, writeMemoryEvents(t, "0"))
	attempts := 0
	m.waitExited = func(*firecracker.MicroVM) (firecracker.ExitInfo, bool) {
		attempts++
		return firecracker.ExitInfo{Status: "exit status 0"}, true
	}
	m.SetAgentBusyGrace(DefaultAgentBusyGrace)
	return m, sess, &attempts
}

// A sandbox that ran its max lifetime is paused even while its agent works;
// a working agent still holds off the idle pause.
func TestReaperPausesAtTheMaxLifetimeWhileTheAgentWorks(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		maxLifetime time.Duration
		wantPause   bool
	}{
		"idle, agent working":            {0, false},
		"past its max lifetime, working": {time.Hour, true},
	} {
		t.Run(name, func(t *testing.T) {
			m, sess, attempts := lifetimeTestManager(t)
			sess.MaxLifetime = c.maxLifetime
			sess.RunningSince = now.Add(-time.Hour)
			sess.agentRecheckAt = now.Add(time.Minute) // the agent was seen working

			m.reapOnce(context.Background(), now)

			if paused := *attempts > 0; paused != c.wantPause {
				t.Fatalf("pause attempted = %v, want %v", paused, c.wantPause)
			}
		})
	}
}

// pauseAtLifetime rechecks under the session lock: a sandbox resumed (its
// clock restarted) or paused since the reaper looked is left as it is.
func TestPauseAtLifetimeLeavesAnOvertakenSandboxAlone(t *testing.T) {
	now := time.Now()
	for name, overtake := range map[string]func(*Session){
		"resumed meanwhile": func(s *Session) { s.RunningSince = now.Add(-time.Minute) },
		"paused meanwhile":  func(s *Session) { s.State = StatePaused; s.PausedAt = now },
	} {
		t.Run(name, func(t *testing.T) {
			m, sess, attempts := lifetimeTestManager(t)
			states := 0
			m.onState = func(string, string, string) error { states++; return nil }
			sess.MaxLifetime = time.Hour
			sess.RunningSince = now.Add(-2 * time.Hour)
			overtake(sess)
			before := sess.State

			if err := m.pauseAtLifetime(context.Background(), sess.ID, now); err != nil {
				t.Fatal(err)
			}
			if *attempts != 0 || states != 0 || sess.State != before {
				t.Fatalf("overtaken sandbox touched: pause attempts %d, state reports %d, state %s (was %s)",
					*attempts, states, sess.State, before)
			}
		})
	}
}
