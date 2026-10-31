package firecracker

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"
)

// reseedRequest is what the host sends.
type reseedRequest struct {
	Type             string `json:"type"`
	Entropy          []byte `json:"entropy"`
	HostTimeUnixNano int64  `json:"host_time_unix_nano"`
}

// guestAnswering decodes one request, passes it on, and answers it with answer.
func guestAnswering(t *testing.T, guest net.Conn, answer any) <-chan reseedRequest {
	t.Helper()
	requests := make(chan reseedRequest, 1)
	go func() {
		var req reseedRequest
		if err := json.NewDecoder(guest).Decode(&req); err != nil {
			return
		}
		if req.Type == "reseed" {
			requests <- req
		}
		_ = json.NewEncoder(guest).Encode(answer)
	}()
	return requests
}

func TestReseedSendsFreshHostEntropy(t *testing.T) {
	var got [][]byte
	for range 2 {
		host, guest := net.Pipe()
		requests := guestAnswering(t, guest, map[string]any{"success": true, "reseeded": true})
		if _, err := NewVsockClient("unused").ReseedOnConn(host); err != nil {
			t.Fatal(err)
		}
		seed := (<-requests).Entropy
		if len(seed) != guestReseedBytes {
			t.Fatalf("seed is %d bytes, want %d", len(seed), guestReseedBytes)
		}
		got = append(got, seed)
		host.Close()
		guest.Close()
	}
	if bytes.Equal(got[0], got[1]) {
		t.Fatal("two reseeds sent the same entropy")
	}
}

// An agent from before reseeding treats the request as an execute request
// and answers with an execute response; that's "unsupported", not a failure.
func TestReseedOnAnOldGuestIsUnsupported(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	defer guest.Close()
	guestAnswering(t, guest, ExecuteResponse{Stderr: "unsupported language: ", ExitCode: 1})
	if _, err := NewVsockClient("unused").ReseedOnConn(host); !errors.Is(err, ErrReseedUnsupported) {
		t.Fatalf("err = %v, want ErrReseedUnsupported", err)
	}
}

func TestReseedFailureIsReported(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	defer guest.Close()
	guestAnswering(t, guest, map[string]any{"success": false, "reseeded": false, "error": "RNDRESEEDCRNG: operation not permitted"})
	_, err := NewVsockClient("unused").ReseedOnConn(host)
	if err == nil || errors.Is(err, ErrReseedUnsupported) {
		t.Fatalf("err = %v, want a reseed failure", err)
	}
}

// The host sends its time with the reseed (a restored guest's clock resumes
// from its snapshot's moment), and learns whether the guest set it.
func TestReseedSendsTheHostTime(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	defer guest.Close()
	requests := guestAnswering(t, guest, map[string]any{"success": true, "reseeded": true, "clock_set": true})
	before := time.Now()
	result, err := NewVsockClient("unused").ReseedOnConn(host)
	if err != nil {
		t.Fatal(err)
	}
	sent := time.Unix(0, (<-requests).HostTimeUnixNano)
	if sent.Before(before) || sent.After(time.Now()) {
		t.Fatalf("host time %s is not the time of sending (%s)", sent, before)
	}
	if !result.ClockSet || result.ClockError != "" {
		t.Fatalf("result = %+v, want the clock set", result)
	}
}

// An agent that reseeds but predates the clock says nothing about it: not
// set, and not an error. One that can't set it says why.
func TestReseedReportsTheGuestClock(t *testing.T) {
	for _, tc := range []struct {
		answer map[string]any
		want   ReseedResult
	}{
		{map[string]any{"success": true, "reseeded": true}, ReseedResult{}},
		{map[string]any{"success": true, "reseeded": true, "clock_set": false, "clock_error": "set clock: operation not permitted"},
			ReseedResult{ClockError: "set clock: operation not permitted"}},
	} {
		host, guest := net.Pipe()
		guestAnswering(t, guest, tc.answer)
		result, err := NewVsockClient("unused").ReseedOnConn(host)
		if err != nil || result != tc.want {
			t.Fatalf("answer %v: result = %+v, err = %v, want %+v", tc.answer, result, err, tc.want)
		}
		host.Close()
		guest.Close()
	}
}
