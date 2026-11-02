package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/middleware"
	"github.com/renderops-ai/renderops-sandbox/db/platform"
	"github.com/renderops-ai/renderops-sandbox/shared/terminal"

	"github.com/coder/websocket"
)

type TerminalAttachmentWorker interface {
	AttachTerminal(context.Context, string, string, string) (terminal.Stream, error)
	CloseTerminal(context.Context, string, string, string) error
}

type terminalWebSocketEvent struct {
	Type     string `json:"type"`
	Columns  uint32 `json:"columns,omitempty"`
	Rows     uint32 `json:"rows,omitempty"`
	ExitCode int32  `json:"exit_code,omitempty"`
	Message  string `json:"message,omitempty"`
}

type terminalStreamResult struct {
	frame terminal.Frame
	err   error
}

// errTerminalWorker marks a failure on the worker side of the bridge.
var errTerminalWorker = errors.New("worker terminal stream")

// errTerminalProtocol marks a message from the client the bridge can't use.
var errTerminalProtocol = errors.New("terminal protocol")

// terminalEnd is why a terminal's bridge stopped. Only the program exiting
// or the client closing is a normal closure; anything else (the client
// stopped answering, the worker stream broke) closes with another status
// and a reason, so a client can tell "the program ended" from "the
// connection was lost" and reconnect.
type terminalEnd struct {
	status websocket.StatusCode
	reason string // short: it goes in the close frame (at most 123 bytes)
	err    error
}

var terminalClosed = terminalEnd{status: websocket.StatusNormalClosure, reason: "terminal closed"}

func terminalLost(status websocket.StatusCode, reason string, err error) terminalEnd {
	return terminalEnd{status: status, reason: reason, err: err}
}

// terminalDropLogger receives terminal.dropped audit events (the admin page's
// Agents panel); nil records nothing. Set once at startup.
var terminalDropLogger platform.UsageLogger

// RecordTerminalDropsTo makes every terminal that ends without its program
// exiting an audit event (action terminal.dropped, outcome failure).
func RecordTerminalDropsTo(logger platform.UsageLogger) { terminalDropLogger = logger }

func AttachTerminalHandler(placements TerminalPlacementResolver, workers TerminalAttachmentWorker, terminals *terminal.Manager, allowedOrigins []string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		requestID := middleware.RequestIDFromContext(r.Context())
		terminalID := r.PathValue("terminalID")
		session, err := terminals.Consume(r.URL.Query().Get("token"))
		if err != nil || session.ID != terminalID {
			writeTerminalError(w, http.StatusUnauthorized, "invalid_terminal_token", "terminal attachment token is invalid or expired", requestID)
			return
		}

		placement, err := placements.Placement(r.Context(), session.SandboxID)
		if err != nil || placement.WorkerID != session.WorkerID {
			terminals.Cancel(terminalID)
			writeTerminalError(w, http.StatusServiceUnavailable, "terminal_placement_unavailable", "terminal worker placement is unavailable", requestID)
			return
		}

		streamCtx, cancelStream := context.WithCancel(r.Context())
		startupTimer := time.AfterFunc(15*time.Second, cancelStream)
		stream, err := workers.AttachTerminal(streamCtx, placement.Endpoint, session.SandboxID, terminalID)
		if !startupTimer.Stop() && err == nil {
			err = context.DeadlineExceeded
		}
		if err == nil && streamCtx.Err() != nil {
			err = streamCtx.Err()
		}
		if err != nil {
			cancelStream()
			terminals.Cancel(terminalID)
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = workers.CloseTerminal(cleanupCtx, placement.Endpoint, session.SandboxID, terminalID)
			cleanupCancel()
			writeTerminalError(w, http.StatusBadGateway, "terminal_attachment_failed", "worker failed to attach terminal", requestID)
			return
		}
		defer cancelStream()
		defer terminals.Cancel(terminalID)
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = workers.CloseTerminal(ctx, placement.Endpoint, session.SandboxID, terminalID)
		}()

		connection, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			OriginPatterns:  allowedOrigins,
			CompressionMode: websocket.CompressionDisabled,
		})
		if err != nil {
			return
		}
		connection.SetReadLimit(64 * 1024)

		end := terminalClosed
		if err := writeTerminalWebSocketEvent(r.Context(), connection, terminalWebSocketEvent{Type: "ready"}); err != nil {
			end = terminalLost(websocket.StatusGoingAway, "client connection lost", err)
		} else {
			end = bridgeTerminalWebSocket(r.Context(), connection, stream)
		}
		if end.status != websocket.StatusNormalClosure {
			slog.Warn("terminal stream ended without exit",
				"terminal_id", terminalID, "sandbox_id", session.SandboxID,
				"reason", end.reason, "close_status", int(end.status), "err", end.err, "request_id", requestID)
			if logger := terminalDropLogger; logger != nil {
				recordAuditOutcomeAsync(logger, r, session.UserID, "", "terminal.dropped", "sandbox", session.SandboxID, "failure",
					map[string]any{"reason": end.reason, "terminal_id": terminalID, "close_status": int(end.status), "error": auditError(end.err)})
			}
		}
		_ = connection.Close(end.status, end.reason)
	}
}

// How often the bridge pings the client, and how long it waits for the pong.
var (
	terminalPingInterval = 25 * time.Second
	terminalPongTimeout  = 5 * time.Second
)

// bridgeTerminalWebSocket copies frames both ways until the program exits,
// the client closes, or either side fails, and says which.
func bridgeTerminalWebSocket(ctx context.Context, connection *websocket.Conn, stream terminal.Stream) terminalEnd {
	workerFrames := make(chan terminalStreamResult, 1)
	webSocketFrames := make(chan terminalStreamResult, 1)
	go receiveWorkerTerminalFrames(stream, workerFrames)
	go receiveWebSocketTerminalFrames(ctx, connection, stream, webSocketFrames)

	// A ping waits for its pong in its own goroutine, so output keeps flowing
	// meanwhile; one ping at a time.
	ping := time.NewTicker(terminalPingInterval)
	defer ping.Stop()
	pongs := make(chan error, 1)
	pinging := false
	for {
		select {
		case <-ctx.Done():
			return terminalLost(websocket.StatusGoingAway, "request ended", ctx.Err())
		case <-ping.C:
			if pinging {
				continue
			}
			pinging = true
			go func() {
				pingCtx, cancel := context.WithTimeout(ctx, terminalPongTimeout)
				defer cancel()
				pongs <- connection.Ping(pingCtx)
			}()
		case err := <-pongs:
			pinging = false
			if err != nil {
				return terminalLost(websocket.StatusGoingAway, "client did not answer ping", err)
			}
		case result := <-webSocketFrames:
			switch {
			case errors.Is(result.err, io.EOF):
				return terminalClosed
			case errors.Is(result.err, errTerminalWorker):
				return terminalLost(websocket.StatusInternalError, "sandbox terminal stream lost", result.err)
			case errors.Is(result.err, errTerminalProtocol):
				return terminalLost(websocket.StatusPolicyViolation, "invalid terminal message", result.err)
			case result.err != nil:
				return terminalLost(websocket.StatusGoingAway, "client connection lost", result.err)
			}
			if result.frame.Type == terminal.FrameClose {
				return terminalClosed
			}
		case result := <-workerFrames:
			if result.err != nil {
				return terminalLost(websocket.StatusInternalError, "sandbox terminal stream lost", result.err)
			}
			switch result.frame.Type {
			case terminal.FrameOutput:
				if err := connection.Write(ctx, websocket.MessageBinary, result.frame.Data); err != nil {
					return terminalLost(websocket.StatusGoingAway, "client connection lost", err)
				}
			case terminal.FrameExit:
				_ = writeTerminalWebSocketEvent(ctx, connection, terminalWebSocketEvent{Type: "exit", ExitCode: result.frame.ExitCode})
				return terminalClosed
			case terminal.FrameError:
				_ = writeTerminalWebSocketEvent(ctx, connection, terminalWebSocketEvent{Type: "error", Message: result.frame.Message})
				return terminalLost(websocket.StatusInternalError, "sandbox terminal error", errors.New(result.frame.Message))
			}
		}
	}
}

func receiveWorkerTerminalFrames(stream terminal.Stream, results chan<- terminalStreamResult) {
	for {
		frame, err := stream.Receive()
		results <- terminalStreamResult{frame: frame, err: err}
		if err != nil || frame.Type == terminal.FrameExit || frame.Type == terminal.FrameError {
			return
		}
	}
}

func receiveWebSocketTerminalFrames(ctx context.Context, connection *websocket.Conn, stream terminal.Stream, results chan<- terminalStreamResult) {
	for {
		messageType, payload, err := connection.Read(ctx)
		if err != nil {
			if websocket.CloseStatus(err) == websocket.StatusNormalClosure {
				err = io.EOF
			}
			results <- terminalStreamResult{err: err}
			return
		}

		var frame terminal.Frame
		switch messageType {
		case websocket.MessageBinary:
			frame = terminal.Frame{Type: terminal.FrameInput, Data: payload}
		case websocket.MessageText:
			var event terminalWebSocketEvent
			if err := json.Unmarshal(payload, &event); err != nil {
				results <- terminalStreamResult{err: fmt.Errorf("%w: invalid terminal control message", errTerminalProtocol)}
				return
			}
			switch event.Type {
			case "resize":
				frame = terminal.Frame{Type: terminal.FrameResize, Columns: event.Columns, Rows: event.Rows}
			case "close":
				frame = terminal.Frame{Type: terminal.FrameClose}
			default:
				results <- terminalStreamResult{err: fmt.Errorf("%w: unsupported terminal control message %q", errTerminalProtocol, event.Type)}
				return
			}
		default:
			results <- terminalStreamResult{err: fmt.Errorf("%w: unsupported WebSocket message type", errTerminalProtocol)}
			return
		}
		if err := stream.Send(frame); err != nil {
			results <- terminalStreamResult{err: fmt.Errorf("%w: %w", errTerminalWorker, err)}
			return
		}
		// Only the end is reported. A report per frame would block this
		// reader whenever the bridge is busy (writing output, or waiting for a
		// pong), and then nothing reads the client's pong: coder/websocket
		// handles control frames inside Read.
		if frame.Type == terminal.FrameClose {
			results <- terminalStreamResult{frame: frame}
			return
		}
	}
}

func writeTerminalWebSocketEvent(ctx context.Context, connection *websocket.Conn, event terminalWebSocketEvent) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return connection.Write(ctx, websocket.MessageText, payload)
}
