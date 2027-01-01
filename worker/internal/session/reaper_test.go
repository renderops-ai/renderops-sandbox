package session

import (
	"testing"
	"time"
)

func TestReapActionFor(t *testing.T) {
	now := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name           string
		sess           Session
		terminalUsedAt time.Time // last typing or output in a terminal, if any
		want           reapAction
	}{
		{
			name: "active session reaches idle timeout",
			sess: Session{State: StateActive, LastUsed: now.Add(-5 * time.Minute), IdleTimeout: 5 * time.Minute},
			want: reapPause,
		},
		{
			name: "recently active session remains active",
			sess: Session{State: StateActive, LastUsed: now.Add(-time.Minute), IdleTimeout: 5 * time.Minute},
			want: reapNone,
		},
		{
			name: "open but quiet terminal does not prevent idle pause",
			sess: Session{State: StateActive, LastUsed: now.Add(-10 * time.Minute), IdleTimeout: 5 * time.Minute, Terminals: map[string]struct{}{"terminal-1": {}}},
			want: reapPause,
		},
		{
			name:           "recent typing or output in a terminal holds off idle pause",
			sess:           Session{State: StateActive, LastUsed: now.Add(-10 * time.Minute), IdleTimeout: 5 * time.Minute, Terminals: map[string]struct{}{"terminal-1": {}}},
			terminalUsedAt: now.Add(-time.Minute),
			want:           reapNone,
		},
		{
			name:           "terminal quiet for the idle timeout pauses",
			sess:           Session{State: StateActive, LastUsed: now.Add(-10 * time.Minute), IdleTimeout: 5 * time.Minute, Terminals: map[string]struct{}{"terminal-1": {}}},
			terminalUsedAt: now.Add(-5 * time.Minute),
			want:           reapPause,
		},
		{
			name: "maximum lifetime pauses despite an open terminal",
			sess: Session{State: StateActive, CreatedAt: now.Add(-time.Hour), MaxLifetime: time.Hour, Terminals: map[string]struct{}{"terminal-1": {}}},
			want: reapLifetimePause,
		},
		{
			name: "working agent never extends the maximum lifetime",
			sess: Session{State: StateActive, CreatedAt: now.Add(-time.Hour), MaxLifetime: time.Hour, LastUsed: now.Add(-10 * time.Minute), IdleTimeout: 5 * time.Minute, agentRecheckAt: now.Add(time.Minute)},
			want: reapLifetimePause,
		},
		{
			name: "a resume restarts the running clock",
			sess: Session{State: StateActive, CreatedAt: now.Add(-30 * time.Hour), RunningSince: now.Add(-time.Hour), MaxLifetime: 24 * time.Hour, LastUsed: now, IdleTimeout: 20 * time.Minute},
			want: reapNone,
		},
		{
			name: "running its max lifetime since the last resume pauses",
			sess: Session{State: StateActive, CreatedAt: now.Add(-30 * time.Hour), RunningSince: now.Add(-24 * time.Hour), MaxLifetime: 24 * time.Hour, LastUsed: now, IdleTimeout: 20 * time.Minute},
			want: reapLifetimePause,
		},
		{
			name: "paused time never counts toward the max lifetime",
			sess: Session{State: StatePaused, CreatedAt: now.Add(-30 * time.Hour), MaxLifetime: 24 * time.Hour, PausedAt: now.Add(-6 * time.Hour)},
			want: reapNone,
		},
		{
			name: "paused session reaches retention ttl",
			sess: Session{State: StatePaused, PausedAt: now.Add(-defaultPausedRetention)},
			want: reapDestroy,
		},
		{
			name: "paused session remains retained",
			sess: Session{State: StatePaused, PausedAt: now.Add(-defaultPausedRetention + time.Minute)},
			want: reapNone,
		},
		{
			name: "a week paused is no longer the end",
			sess: Session{State: StatePaused, PausedAt: now.Add(-7*24*time.Hour - time.Minute)},
			want: reapNone,
		},
		{
			name: "its own paused retention",
			sess: Session{State: StatePaused, PausedAt: now.Add(-time.Hour), PausedRetention: time.Hour},
			want: reapDestroy,
		},
		{
			name: "within its own paused retention",
			sess: Session{State: StatePaused, PausedAt: now.Add(-59 * time.Minute), PausedRetention: time.Hour},
			want: reapNone,
		},
	}

	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			if !tt.terminalUsedAt.IsZero() {
				tt.sess.terminalUsedAt.Store(tt.terminalUsedAt.UnixNano())
			}
			if got := reapActionFor(&tt.sess, now); got != tt.want {
				t.Fatalf("reapActionFor() = %v, want %v", got, tt.want)
			}
		})
	}
}
