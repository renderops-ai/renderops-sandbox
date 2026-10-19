package session

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"backend/internal/executor/firecracker"
)

// Closing a terminal starts the idle countdown afresh: an open terminal
// holds off the idle pause, and typing in it isn't otherwise counted, so a
// sandbox used through a terminal for longer than its idle timeout would
// pause the moment the terminal closed (or dropped).
func TestClosingATerminalRestartsTheIdleCountdown(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	defer guest.Close()
	go func() { // the guest agent answers terminal_close
		var req struct {
			Type string `json:"type"`
		}
		if err := json.NewDecoder(guest).Decode(&req); err != nil || req.Type != "terminal_close" {
			return
		}
		_ = json.NewEncoder(guest).Encode(map[string]any{"success": true})
	}()

	openedAt := time.Now().Add(-6 * time.Minute) // used for 6 min, idle timeout 5
	m := &Manager{store: NewStore(10)}
	sess := &Session{ID: "s", State: StateActive, VM: &firecracker.MicroVM{}, VsockConn: host,
		LastUsed: openedAt, IdleTimeout: 5 * time.Minute, Terminals: map[string]struct{}{"term_1": {}}}
	if err := m.store.Add(sess); err != nil {
		t.Fatal(err)
	}

	before := time.Now()
	if err := m.CloseTerminal(context.Background(), "s", "term_1"); err != nil {
		t.Fatal(err)
	}
	if len(sess.Terminals) != 0 {
		t.Fatalf("terminal still open: %v", sess.Terminals)
	}
	if sess.LastUsed.Before(before) {
		t.Fatalf("idle countdown not restarted: last used %v (closed at %v), so it would pause at once", sess.LastUsed, before)
	}
}
