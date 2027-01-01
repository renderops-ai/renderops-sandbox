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

// A sandbox past its max lifetime keeps running while its agent works, and
// pauses once the agent is not seen working; a working agent also holds off
// the idle pause.
func TestReaperLetsAWorkingAgentRunPastItsMaxLifetime(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		maxLifetime time.Duration
		working     bool
		wantPause   bool
	}{
		"idle, agent working":                      {0, true, false},
		"past its max lifetime, agent working":     {time.Hour, true, false},
		"past its max lifetime, agent not working": {time.Hour, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			m, sess, attempts := lifetimeTestManager(t)
			sess.MaxLifetime = c.maxLifetime
			sess.RunningSince = now.Add(-time.Hour)
			if c.working {
				sess.agentRecheckAt = now.Add(time.Minute) // the agent was seen working
			} else {
				m.SetAgentBusyGrace(0) // no agent keeps it awake
			}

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
