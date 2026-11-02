package session

import (
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/terminal"
)

// fakeTerminalStream hands out queued frames on Receive and records Sends.
type fakeTerminalStream struct {
	in   []terminal.Frame
	sent []terminal.Frame
}

func (f *fakeTerminalStream) Send(frame terminal.Frame) error {
	f.sent = append(f.sent, frame)
	return nil
}

func (f *fakeTerminalStream) Receive() (terminal.Frame, error) {
	frame := f.in[0]
	f.in = f.in[1:]
	return frame, nil
}

// Typing and output mark the sandbox in use; the ready frame, resizes and
// the exit don't, and every frame still passes through unchanged.
func TestTerminalTypingAndOutputCountAsActivity(t *testing.T) {
	longAgo := time.Now().Add(-time.Hour)
	tests := []struct {
		name   string
		frame  terminal.Frame
		send   bool // towards the user (Send) rather than from them (Receive)
		counts bool
	}{
		{"output", terminal.Frame{Type: terminal.FrameOutput, Data: []byte("building…")}, true, true},
		{"typing", terminal.Frame{Type: terminal.FrameInput, Data: []byte("ls\r")}, false, true},
		{"ready", terminal.Frame{Type: terminal.FrameReady}, true, false},
		{"exit", terminal.Frame{Type: terminal.FrameExit, ExitCode: -1}, true, false},
		{"resize", terminal.Frame{Type: terminal.FrameResize, Columns: 120, Rows: 40}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sess := &Session{LastUsed: longAgo}
			fake := &fakeTerminalStream{in: []terminal.Frame{tt.frame}}
			stream := activityStream{Stream: fake, sess: sess}
			before := time.Now()
			if tt.send {
				if err := stream.Send(tt.frame); err != nil {
					t.Fatal(err)
				}
				if len(fake.sent) != 1 || fake.sent[0].Type != tt.frame.Type {
					t.Fatalf("sent %+v", fake.sent)
				}
			} else {
				got, err := stream.Receive()
				if err != nil || got.Type != tt.frame.Type || string(got.Data) != string(tt.frame.Data) {
					t.Fatalf("received %+v, %v", got, err)
				}
			}
			last := sess.lastActivity()
			if tt.counts && last.Before(before) {
				t.Fatalf("%s did not count: last activity %v", tt.name, last)
			}
			if !tt.counts && !last.Equal(longAgo) {
				t.Fatalf("%s counted: last activity %v", tt.name, last)
			}
		})
	}
}

// lastActivity is whichever came later: LastUsed or terminal use.
func TestLastActivityTakesTheLaterOfUseAndTerminal(t *testing.T) {
	now := time.Now()
	sess := &Session{LastUsed: now}
	sess.terminalUsedAt.Store(now.Add(-time.Minute).UnixNano())
	if got := sess.lastActivity(); !got.Equal(now) {
		t.Fatalf("older terminal use won: %v", got)
	}
	sess.terminalUsedAt.Store(now.Add(time.Minute).UnixNano())
	if got := sess.lastActivity(); !got.Equal(now.Add(time.Minute)) {
		t.Fatalf("newer terminal use ignored: %v", got)
	}
}
