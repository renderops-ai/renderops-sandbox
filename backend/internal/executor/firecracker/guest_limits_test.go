package firecracker

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// endless is a guest that never stops sending (no newline, no end).
type endless struct{ read int64 }

func (e *endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	e.read += int64(len(p))
	return len(p), nil
}

func TestDecodeGuestStopsAtTheCap(t *testing.T) {
	// A never-ending JSON string: the decoder must give up at the cap.
	src := &endless{}
	var v struct{ Stdout string }
	err := decodeGuest(io.MultiReader(strings.NewReader(`{"stdout":"`), src), 1<<20, &v)
	if !errors.Is(err, ErrGuestResponseTooLarge) {
		t.Fatalf("err = %v, want ErrGuestResponseTooLarge", err)
	}
	if src.read > 2<<20 {
		t.Fatalf("read %d bytes past a 1 MiB cap", src.read)
	}

	// An answer within the cap decodes as before.
	if err := decodeGuest(strings.NewReader(`{"stdout":"hi"}`+"\n"), 1<<20, &v); err != nil || v.Stdout != "hi" {
		t.Fatalf("small answer: %+v, %v", v, err)
	}
	// Malformed but small is a decode error, not "too large".
	if err := decodeGuest(strings.NewReader(`{"stdout":`), 1<<20, &v); err == nil || errors.Is(err, ErrGuestResponseTooLarge) {
		t.Fatalf("truncated answer: %v", err)
	}
}

// A guest answering a control request with more than its cap is refused,
// and the host stops reading at the cap.
func TestControlAnswerOverTheCapIsRefused(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	defer guest.Close()
	go func() {
		_, _ = bufio.NewReader(guest).ReadBytes('\n') // the set_env request
		_, _ = guest.Write([]byte(`{"success":true,"error":"` + strings.Repeat("x", maxGuestControlResponse) + `"}` + "\n"))
	}()
	err := NewVsockClient("unused").SetEnvOnConn(host, map[string]string{"A": "1"})
	if !errors.Is(err, ErrGuestResponseTooLarge) {
		t.Fatalf("err = %v, want ErrGuestResponseTooLarge", err)
	}
}

// An exec answer of real size (a 2 MiB file chunk, base64) still works.
func TestExecAnswerOfRealSizeStillWorks(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	defer guest.Close()
	big := strings.Repeat("QUJD", (3<<20)/4) // ~3 MiB, like a base64 2 MiB chunk
	go func() {
		_, _ = bufio.NewReader(guest).ReadBytes('\n')
		_ = json.NewEncoder(guest).Encode(ExecuteResponse{Stdout: big, ExitCode: 0})
	}()
	res, err := NewVsockClient("unused").ExecOnConn(host, "cat chunk", 5)
	if err != nil || len(res.Stdout) != len(big) {
		t.Fatalf("exec: %d bytes, %v", len(res.Stdout), err)
	}
}

func TestReadGuestLineIsBounded(t *testing.T) {
	src := &endless{}
	_, err := readGuestLine(bufio.NewReaderSize(src, 4096), 64<<10)
	if !errors.Is(err, ErrGuestResponseTooLarge) {
		t.Fatalf("err = %v, want ErrGuestResponseTooLarge", err)
	}
	if src.read > 64<<10+8192 {
		t.Fatalf("read %d bytes past a 64 KiB cap", src.read)
	}
	line, err := readGuestLine(bufio.NewReader(strings.NewReader("{\"success\":true}\nrest")), 64<<10)
	if err != nil || string(line) != "{\"success\":true}\n" {
		t.Fatalf("line = %q, %v", line, err)
	}
}

// The terminal attach answer is read with a deadline: a guest that never
// answers doesn't hold the attach forever.
func TestReadGuestLineReturnsOnTimeout(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	defer guest.Close()
	_ = host.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	done := make(chan error, 1)
	go func() {
		_, err := readGuestLine(bufio.NewReader(host), 64<<10)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("no error from a silent guest")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("read never returned")
	}
}
