package handler

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/renderops-ai/renderops-sandbox/shared/terminal"
)

// quietStream is a sandbox terminal that takes input and never writes.
type quietStream struct {
	mu     sync.Mutex
	inputs int
	done   chan struct{}
}

func (s *quietStream) Send(f terminal.Frame) error {
	if f.Type == terminal.FrameInput {
		s.mu.Lock()
		s.inputs++
		s.mu.Unlock()
	}
	return nil
}

func (s *quietStream) Receive() (terminal.Frame, error) {
	<-s.done
	return terminal.Frame{}, io.EOF
}

func (s *quietStream) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inputs
}

// delayLine copies src to dst, delivering each chunk `delay` after it was
// read, in order: one direction of a long, lossless link.
func delayLine(dst io.Writer, src io.Reader, delay time.Duration) {
	type chunk struct {
		due  time.Time
		data []byte
	}
	queue := make(chan chunk, 4096)
	go func() {
		for c := range queue {
			time.Sleep(time.Until(c.due))
			if _, err := dst.Write(c.data); err != nil {
				return
			}
		}
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			queue <- chunk{time.Now().Add(delay), append([]byte(nil), buf[:n]...)}
		}
		if err != nil {
			close(queue)
			return
		}
	}
}

// slowLink forwards to target with oneWay delay in each direction and
// returns the address to dial.
func slowLink(t *testing.T, target string, oneWay time.Duration) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			go delayLine(s, c, oneWay)
			go delayLine(c, s, oneWay)
		}
	}()
	return ln.Addr().String()
}

// bridgeOverSlowLink serves the bridge behind a 250 ms round trip and
// returns the client connection and the bridge's end.
func bridgeOverSlowLink(t *testing.T, ctx context.Context, stream terminal.Stream) (*websocket.Conn, <-chan terminalEnd) {
	t.Helper()
	ended := make(chan terminalEnd, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		ended <- bridgeTerminalWebSocket(r.Context(), conn, stream)
		conn.Close(websocket.StatusNormalClosure, "")
	}))
	t.Cleanup(srv.Close)
	addr := slowLink(t, strings.TrimPrefix(srv.URL, "http://"), 125*time.Millisecond)
	client, _, err := websocket.Dial(ctx, "ws://"+addr, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.CloseNow() })
	return client, ended
}

func fastPings(t *testing.T) {
	t.Helper()
	interval, timeout := terminalPingInterval, terminalPongTimeout
	terminalPingInterval, terminalPongTimeout = 300*time.Millisecond, 1500*time.Millisecond
	t.Cleanup(func() { terminalPingInterval, terminalPongTimeout = interval, timeout })
}

// Typing over a long link while the bridge pings must not drop the
// terminal: the pong sits behind the keystrokes, and the bridge has to keep
// reading them to see it (a "client did not answer ping" drop in production).
func TestTerminalBridgeKeepsTypingOverSlowLinkAcrossPings(t *testing.T) {
	fastPings(t)
	stream := &quietStream{done: make(chan struct{})}
	t.Cleanup(func() { close(stream.done) })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client, ended := bridgeOverSlowLink(t, ctx, stream)
	go func() {
		for {
			if _, _, err := client.Read(ctx); err != nil {
				return
			}
		}
	}()

	typing := time.NewTicker(50 * time.Millisecond) // a fast typist
	defer typing.Stop()
	stop := time.After(4 * time.Second) // about 13 pings
	sent := 0
	for {
		select {
		case end := <-ended:
			t.Fatalf("terminal dropped after %d keystrokes (%d delivered): %s: %v", sent, stream.count(), end.reason, end.err)
		case <-typing.C:
			if err := client.Write(ctx, websocket.MessageBinary, []byte("a")); err != nil {
				t.Fatalf("write: %v", err)
			}
			sent++
		case <-stop:
			// Everything typed arrives (the last ones are still on the wire).
			deadline := time.Now().Add(2 * time.Second)
			for stream.count() < sent && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if got := stream.count(); got != sent {
				t.Fatalf("delivered %d of %d keystrokes", got, sent)
			}
			return
		}
	}
}

// A client that never answers pings is still dropped.
func TestTerminalBridgeDropsClientThatNeverAnswersPings(t *testing.T) {
	fastPings(t)
	stream := &quietStream{done: make(chan struct{})}
	t.Cleanup(func() { close(stream.done) })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, ended := bridgeOverSlowLink(t, ctx, stream) // never reads: no pongs

	select {
	case end := <-ended:
		if end.reason != "client did not answer ping" || end.status != websocket.StatusGoingAway {
			t.Fatalf("end = %q (%d), want client did not answer ping (1001)", end.reason, end.status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a client that never answers pings was not dropped")
	}
}
