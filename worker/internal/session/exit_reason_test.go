package session

import (
	"errors"
	"github.com/renderops-ai/renderops-sandbox/shared/exitreason"
	"testing"
	"time"
)

func TestExpiryReasons(t *testing.T) {
	now := time.Now()
	cases := []struct {
		sess Session
		want string
	}{
		// The max lifetime pauses a sandbox; it is no exit.
		{Session{State: StateActive, CreatedAt: now.Add(-time.Hour), MaxLifetime: time.Hour}, exitreason.Unknown},
		{Session{State: StatePaused, PausedAt: now.Add(-defaultPausedRetention)}, exitreason.PausedExpired},
		{Session{State: StateActive, LastUsed: now.Add(-time.Hour), IdleTimeout: time.Minute}, exitreason.Unknown},
		{Session{State: StatePaused, PausedAt: now.Add(-defaultPausedRetention), CreatedAt: now.Add(-time.Hour), MaxLifetime: time.Hour}, exitreason.PausedExpired},
		{Session{State: StatePaused, PausedAt: now.Add(-2 * time.Hour), PausedRetention: time.Hour}, exitreason.PausedExpired},
		{Session{State: StatePaused, PausedAt: now.Add(-2 * time.Hour)}, exitreason.Unknown},
	}
	for i := range cases {
		tc := &cases[i]
		if got := reapExitReason(&tc.sess, now); got != tc.want {
			t.Fatalf("got %s want %s", got, tc.want)
		}
	}
}

func TestExitHookAndLegacyFallback(t *testing.T) {
	legacy := 0
	m := &Manager{onState: func(_, _, state string) error {
		if state != "destroyed" {
			t.Fatal(state)
		}
		legacy++
		return nil
	}}
	sess := &Session{ID: "sandbox-1", UserID: "user-1"}
	if err := m.notifyExit(sess, exitreason.Unknown); err != nil || legacy != 1 {
		t.Fatal("legacy hook broken", err)
	}
	want := errors.New("report unavailable")
	m.SetExitHook(func(id, owner, reason string) error {
		if id != sess.ID || owner != sess.UserID || reason != exitreason.PausedExpired {
			t.Fatal("lost cause")
		}
		return want
	})
	if !errors.Is(m.notifyExit(sess, exitreason.PausedExpired), want) || legacy != 1 {
		t.Fatal("reason hook failed or double reported")
	}
}
