package firecracker

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"testing"
)

// guestAnswering decodes one request and answers it with answer.
func guestAnswering(t *testing.T, guest net.Conn, answer any) <-chan []byte {
	t.Helper()
	seeds := make(chan []byte, 1)
	go func() {
		var req struct {
			Type    string `json:"type"`
			Entropy []byte `json:"entropy"`
		}
		if err := json.NewDecoder(guest).Decode(&req); err != nil {
			return
		}
		if req.Type == "reseed" {
			seeds <- req.Entropy
		}
		_ = json.NewEncoder(guest).Encode(answer)
	}()
	return seeds
}

func TestReseedSendsFreshHostEntropy(t *testing.T) {
	var got [][]byte
	for range 2 {
		host, guest := net.Pipe()
		seeds := guestAnswering(t, guest, map[string]any{"success": true, "reseeded": true})
		if err := NewVsockClient("unused").ReseedOnConn(host); err != nil {
			t.Fatal(err)
		}
		seed := <-seeds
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
	if err := NewVsockClient("unused").ReseedOnConn(host); !errors.Is(err, ErrReseedUnsupported) {
		t.Fatalf("err = %v, want ErrReseedUnsupported", err)
	}
}

func TestReseedFailureIsReported(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	defer guest.Close()
	guestAnswering(t, guest, map[string]any{"success": false, "reseeded": false, "error": "RNDRESEEDCRNG: operation not permitted"})
	err := NewVsockClient("unused").ReseedOnConn(host)
	if err == nil || errors.Is(err, ErrReseedUnsupported) {
		t.Fatalf("err = %v, want a reseed failure", err)
	}
}
