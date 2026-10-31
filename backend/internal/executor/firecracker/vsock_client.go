package firecracker

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// Caps on what the host reads from the guest agent. The guest controls what
// it sends, so a decode without a cap lets a misbehaving guest grow the
// worker's memory until it dies (and takes every sandbox on the host with
// it). Exec and execute answers carry command output; the largest the
// platform asks for is a 2 MiB file or patch chunk (base64, in JSON), so 64
// MiB leaves plenty of room. Control answers are a few bytes.
const (
	maxGuestExecResponse    = 64 << 20
	maxGuestControlResponse = 64 << 10
)

// ErrGuestResponseTooLarge: the guest's answer was over its cap.
var ErrGuestResponseTooLarge = errors.New("guest response too large")

// decodeGuest decodes one JSON answer from the guest, reading at most limit
// bytes of it.
func decodeGuest(r io.Reader, limit int64, v any) error {
	lr := &io.LimitedReader{R: r, N: limit}
	if err := json.NewDecoder(lr).Decode(v); err != nil {
		if lr.N <= 0 {
			return fmt.Errorf("%w (over %d bytes)", ErrGuestResponseTooLarge, limit)
		}
		return err
	}
	return nil
}

// VsockClient handles communication with the guest agent via vsock
type VsockClient struct {
	socketPath string
	timeout    time.Duration
}

// ExecuteRequest matches the guest agent's ExecutionRequest
type ExecuteRequest struct {
	Code     string `json:"code"`
	Language string `json:"language"`
	Mode     string `json:"mode"`
	Timeout  int    `json:"timeout"` // seconds
}

// ExecuteResponse matches the guest agent's ExecutionResponse
type ExecuteResponse struct {
	Stdout   string  `json:"stdout"`
	Stderr   string  `json:"stderr"`
	ExitCode int     `json:"exit_code"`
	Duration float64 `json:"duration"`
}

type TerminalOpenRequest struct {
	TerminalID string            `json:"terminal_id"`
	Hostname   string            `json:"hostname,omitempty"`
	Shell      string            `json:"shell"`
	Columns    uint16            `json:"columns"`
	Rows       uint16            `json:"rows"`
	Env        map[string]string `json:"env,omitempty"`
}

func NewVsockClient(socketPath string) *VsockClient {
	return &VsockClient{
		socketPath: socketPath,
		timeout:    60 * time.Second,
	}
}

// Ping tests whether the guest agent is ready by doing the vsock handshake
// and checking for an "OK" response. Used by the pool to verify a VM is
// actually accepting connections before it is made available for requests.
func (v *VsockClient) Ping() (ok bool, stage string, elapsed time.Duration) {
	t := time.Now()
	conn, err := net.DialTimeout("unix", v.socketPath, 2*time.Second)
	if err != nil {
		return false, "connect", time.Since(t)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err = conn.Write([]byte("CONNECT 52\n")); err != nil {
		return false, "write", time.Since(t)
	}
	buf := make([]byte, 32)
	n, err := conn.Read(buf)
	if err != nil || n < 2 {
		return false, "read", time.Since(t)
	}
	if string(buf[:2]) != "OK" {
		return false, "handshake", time.Since(t)
	}
	return true, "ok", time.Since(t)
}

// Connect opens a persistent vsock connection to the guest agent.
// The caller is responsible for closing the connection when done (e.g. on session destroy).
func (v *VsockClient) Connect() (net.Conn, error) {
	return v.dial()
}

// ResetRuntimesOnConn tells the guest agent to tear down all stateful language runtimes
// (Python kernels, Node bridge, bash shell) so the next execution starts fresh. Used on
// resume for a consistent cross-language contract (in-memory interpreter state resets;
// filesystem/env persist) and to avoid ZMQ kernels left degraded by a snapshot restore.
func (v *VsockClient) ResetRuntimesOnConn(conn net.Conn) error {
	req := struct {
		Type string `json:"type"`
	}{Type: "reset_runtimes"}

	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return fmt.Errorf("send reset_runtimes: %w", err)
	}

	var resp struct {
		Success bool `json:"success"`
	}
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return fmt.Errorf("set reset_runtimes deadline: %w", err)
	}
	defer func() { _ = conn.SetDeadline(time.Time{}) }()
	if err := decodeGuest(conn, maxGuestControlResponse, &resp); err != nil {
		return fmt.Errorf("read reset_runtimes response: %w", err)
	}
	if !resp.Success {
		return fmt.Errorf("reset_runtimes failed")
	}
	return nil
}

// guestReseedBytes is how much host entropy a restored guest gets.
const guestReseedBytes = 64

// ErrReseedUnsupported: the guest agent predates reseeding (it answers the
// request as an unknown execute request).
var ErrReseedUnsupported = errors.New("guest agent cannot reseed its RNG")

// ReseedResult is what a reseed did besides the RNG: whether the guest set
// its clock to the host's. Agents built before that leave ClockSet false
// with no ClockError.
type ReseedResult struct {
	ClockSet   bool
	ClockError string
}

// ReseedOnConn gives the guest fresh host entropy and has its kernel reseed
// the RNG. Sandboxes restored from the same snapshot start with the same RNG
// state, so without this their first "random" bytes (keys, tokens, UUIDs)
// are identical across tenants; Firecracker v1.7 has no VMGenID to do it.
// It also sends the host's time: a restored guest's clock resumes from its
// snapshot's moment, and the agent sets it before the sandbox is handed out.
func (v *VsockClient) ReseedOnConn(conn net.Conn) (ReseedResult, error) {
	seed := make([]byte, guestReseedBytes)
	if _, err := rand.Read(seed); err != nil {
		return ReseedResult{}, fmt.Errorf("read host entropy: %w", err)
	}
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return ReseedResult{}, fmt.Errorf("set reseed deadline: %w", err)
	}
	defer func() { _ = conn.SetDeadline(time.Time{}) }()
	req := struct {
		Type             string `json:"type"`
		Entropy          []byte `json:"entropy"`
		HostTimeUnixNano int64  `json:"host_time_unix_nano"`
	}{Type: "reseed", Entropy: seed, HostTimeUnixNano: time.Now().UnixNano()}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return ReseedResult{}, fmt.Errorf("send reseed: %w", err)
	}
	var resp struct {
		Success    bool   `json:"success"`
		Reseeded   *bool  `json:"reseeded"`
		Error      string `json:"error,omitempty"`
		ClockSet   bool   `json:"clock_set"`
		ClockError string `json:"clock_error,omitempty"`
	}
	if err := decodeGuest(conn, maxGuestControlResponse, &resp); err != nil {
		return ReseedResult{}, fmt.Errorf("read reseed response: %w", err)
	}
	if resp.Reseeded == nil {
		return ReseedResult{}, ErrReseedUnsupported
	}
	result := ReseedResult{ClockSet: resp.ClockSet, ClockError: resp.ClockError}
	if !resp.Success {
		return result, fmt.Errorf("reseed failed: %s", resp.Error)
	}
	return result, nil
}

// SetEnvOnConn sends a set_env message on an existing persistent connection.
func (v *VsockClient) SetEnvOnConn(conn net.Conn, env map[string]string) error {
	req := struct {
		Type string            `json:"type"`
		Env  map[string]string `json:"env"`
	}{Type: "set_env", Env: env}

	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return fmt.Errorf("send set_env: %w", err)
	}

	var resp struct {
		Success bool   `json:"success"`
		Error   string `json:"error,omitempty"`
	}
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return fmt.Errorf("set set_env deadline: %w", err)
	}
	defer func() { _ = conn.SetDeadline(time.Time{}) }()
	if err := decodeGuest(conn, maxGuestControlResponse, &resp); err != nil {
		return fmt.Errorf("read set_env response: %w", err)
	}
	if !resp.Success {
		return fmt.Errorf("set_env failed: %s", resp.Error)
	}
	return nil
}

func (v *VsockClient) OpenTerminalOnConn(conn net.Conn, request TerminalOpenRequest) error {
	req := struct {
		Type string `json:"type"`
		TerminalOpenRequest
	}{Type: "terminal_open", TerminalOpenRequest: request}
	return v.terminalRequest(conn, req, "open")
}

func (v *VsockClient) CloseTerminalOnConn(conn net.Conn, terminalID string) error {
	req := struct {
		Type       string `json:"type"`
		TerminalID string `json:"terminal_id"`
	}{Type: "terminal_close", TerminalID: terminalID}
	return v.terminalRequest(conn, req, "close")
}

func (v *VsockClient) CloseAllTerminalsOnConn(conn net.Conn) error {
	req := struct {
		Type string `json:"type"`
	}{Type: "terminal_close_all"}
	return v.terminalRequest(conn, req, "close all")
}

func (v *VsockClient) terminalRequest(conn net.Conn, request any, operation string) error {
	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return fmt.Errorf("send terminal %s request: %w", operation, err)
	}
	var response struct {
		Success bool   `json:"success"`
		Error   string `json:"error,omitempty"`
	}
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return fmt.Errorf("set terminal %s deadline: %w", operation, err)
	}
	defer func() { _ = conn.SetDeadline(time.Time{}) }()
	if err := decodeGuest(conn, maxGuestControlResponse, &response); err != nil {
		return fmt.Errorf("read terminal %s response: %w", operation, err)
	}
	if !response.Success {
		return fmt.Errorf("terminal %s failed: %s", operation, response.Error)
	}
	return nil
}

// ExecOptions changes how the guest agent treats one exec. The zero value is
// ExecOnConn's behavior.
type ExecOptions struct {
	// Quiet asks the guest not to copy the command's output into its output
	// feed (the sandbox's log stream); the output is still returned. A guest
	// agent built before this option ignores it and copies the output.
	Quiet bool
}

// ExecOnConn runs a shell command on an existing persistent connection.
func (v *VsockClient) ExecOnConn(conn net.Conn, command string, timeoutSec int) (*ExecuteResponse, error) {
	return v.ExecOnConnWithOptions(conn, command, timeoutSec, ExecOptions{})
}

// ExecOnConnWithOptions is ExecOnConn with guest exec options. Without
// options the request is exactly ExecOnConn's.
func (v *VsockClient) ExecOnConnWithOptions(conn net.Conn, command string, timeoutSec int, opts ExecOptions) (*ExecuteResponse, error) {
	req := struct {
		Type    string `json:"type"`
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
		Quiet   bool   `json:"quiet,omitempty"`
	}{Type: "exec", Command: command, Timeout: timeoutSec, Quiet: opts.Quiet}

	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return nil, fmt.Errorf("send exec request: %w", err)
	}

	var resp ExecuteResponse
	conn.SetDeadline(time.Now().Add(time.Duration(timeoutSec+10) * time.Second))
	if err := decodeGuest(conn, maxGuestExecResponse, &resp); err != nil {
		return nil, fmt.Errorf("read exec response: %w", err)
	}
	conn.SetDeadline(time.Time{})
	return &resp, nil
}

// ExecuteOnConn runs code on an existing persistent connection.
func (v *VsockClient) ExecuteOnConn(conn net.Conn, code, language, mode string, timeoutSec int) (*ExecuteResponse, error) {
	req := ExecuteRequest{
		Code:     code,
		Language: language,
		Timeout:  timeoutSec,
		Mode:     mode,
	}

	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return nil, fmt.Errorf("send execute request: %w", err)
	}

	var resp ExecuteResponse
	conn.SetDeadline(time.Now().Add(time.Duration(timeoutSec+10) * time.Second))
	if err := decodeGuest(conn, maxGuestExecResponse, &resp); err != nil {
		return nil, fmt.Errorf("read execute response: %w", err)
	}
	conn.SetDeadline(time.Time{})
	return &resp, nil
}

// dial performs the vsock handshake and returns a ready connection.
// How long one connect attempt waits for the guest's "OK": dialAttemptMin at first,
// doubling per attempt up to dialAttemptMax.
const (
	dialAttemptMin = 25 * time.Millisecond
	dialAttemptMax = 3 * time.Second
)

func (v *VsockClient) dial() (net.Conn, error) {
	buf := make([]byte, 32)
	// v.timeout is the overall ceiling. Each attempt waits only briefly for the guest's
	// "OK": a guest listener still rebuilding after a snapshot restore leaves the request
	// pending, and a short wait abandons it fast instead of blocking on one long read (a
	// 3 s wait made resumes stall). The wait doubles per attempt, up to dialAttemptMax, so a
	// guest that is merely slow still gets through, and retries back off 1, 2, 4 ... 50 ms.
	// Safety: we only ever return a connection that got "OK" (the guest accepted it); attempts
	// that time out without OK were never accepted, so closing+retrying them does not consume
	// the one-vsock-connection-per-restore budget.
	perAttemptRead := dialAttemptMin
	pause := readyPollMin
	deadline := time.Now().Add(v.timeout)
	var lastErr error
	for attempt := 0; time.Now().Before(deadline); attempt++ {
		if attempt > 0 {
			time.Sleep(pause)
			pause = min(pause*2, readyPollMax)
			perAttemptRead = min(perAttemptRead*2, dialAttemptMax)
		}
		conn, err := net.DialTimeout("unix", v.socketPath, 5*time.Second)
		if err != nil {
			lastErr = err
			continue
		}
		conn.SetDeadline(time.Now().Add(perAttemptRead))
		if _, err = conn.Write([]byte("CONNECT 52\n")); err != nil {
			conn.Close()
			lastErr = err
			continue
		}
		n, err := conn.Read(buf)
		if err != nil {
			conn.Close()
			lastErr = err
			continue
		}
		if n < 2 || string(buf[:2]) != "OK" {
			conn.Close()
			lastErr = fmt.Errorf("vsock handshake rejected: %s", string(buf[:n]))
			continue
		}
		conn.SetDeadline(time.Time{}) // clear; callers set their own per-op deadlines
		return conn, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("timed out waiting for guest agent")
	}
	return nil, fmt.Errorf("vsock handshake failed: %w", lastErr)
}

func (v *VsockClient) Execute(code, language, mode string, timeoutSec int) (*ExecuteResponse, error) {
	conn, err := v.dial()
	if err != nil {
		return nil, fmt.Errorf("failed to connect: %w", err)
	}
	defer conn.Close()

	req := ExecuteRequest{
		Code:     code,
		Language: language,
		Timeout:  timeoutSec,
		Mode:     mode,
	}

	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}

	var resp ExecuteResponse
	if err := conn.SetDeadline(time.Now().Add(time.Duration(timeoutSec+10) * time.Second)); err != nil {
		return nil, fmt.Errorf("set execute deadline: %w", err)
	}
	if err := decodeGuest(conn, maxGuestExecResponse, &resp); err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	return &resp, nil
}
