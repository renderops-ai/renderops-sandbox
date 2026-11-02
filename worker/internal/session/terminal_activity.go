package session

import (
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/terminal"
)

// A terminal holds off the idle pause only while it is in use: typing into
// it or output from it counts as activity, an open but quiet terminal does
// not. An agent working in one (Claude Code between tool calls) is kept awake
// by the agent-state check instead (agentstate.go). A pause closes the
// sandbox's terminals; their shells and programs stop, the files stay.

// touchTerminal records typing or output in one of the session's terminals.
// It runs on every frame, so it takes no lock.
func (s *Session) touchTerminal() {
	s.terminalUsedAt.Store(time.Now().UnixNano())
}

// lastActivity is when the session was last in use: LastUsed, or later
// typing or output in a terminal. Called with sess.mu held.
func (s *Session) lastActivity() time.Time {
	last := s.LastUsed
	if n := s.terminalUsedAt.Load(); n > 0 {
		if at := time.Unix(0, n); at.After(last) {
			last = at
		}
	}
	return last
}

// activityStream is a terminal stream that marks its session in use on every
// frame of output (Send, towards the user) or typing (Receive, from them).
// Resizes, the ready frame and the exit don't count.
type activityStream struct {
	terminal.Stream
	sess *Session
}

func (s activityStream) Send(frame terminal.Frame) error {
	if frame.Type == terminal.FrameOutput {
		s.sess.touchTerminal()
	}
	return s.Stream.Send(frame)
}

func (s activityStream) Receive() (terminal.Frame, error) {
	frame, err := s.Stream.Receive()
	if err == nil && frame.Type == terminal.FrameInput {
		s.sess.touchTerminal()
	}
	return frame, err
}
