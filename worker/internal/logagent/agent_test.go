package logagent

import (
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/renderops-ai/renderops-sandbox/shared/logstream"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestDiskSpoolSurvivesRestartAndRetriesLostACK(t *testing.T) {
	status := http.StatusServiceUnavailable
	var received []logstream.Event
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Error("missing worker token")
		}
		var batch logstream.Batch
		_ = json.NewDecoder(r.Body).Decode(&batch)
		received = batch.Events
		w.WriteHeader(status)
	}))
	defer server.Close()
	dir := t.TempDir()
	a, err := New(dir, server.URL, "secret", "worker-1")
	if err != nil {
		t.Fatal(err)
	}
	event := logstream.Event{ID: uuid.NewString(), SandboxID: uuid.NewString(), WorkerID: "worker-1", Stream: "stdout", Content: "hello", TS: time.Now().UTC()}
	if err = a.spool([]logstream.Event{event}); err != nil {
		t.Fatal(err)
	}
	if err = a.sendPending(context.Background()); err == nil {
		t.Fatal("failure should retain spool")
	}
	files, _ := os.ReadDir(dir)
	if len(files) != 1 {
		t.Fatal("batch lost")
	}
	a, err = New(dir, server.URL, "secret", "worker-1")
	if err != nil {
		t.Fatal(err)
	}
	status = http.StatusNoContent
	if err = a.sendPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	files, _ = os.ReadDir(dir)
	if len(files) != 0 || len(received) != 1 || received[0].ID != event.ID {
		t.Fatal("bad ACK/replay")
	}
	event.TS = time.Now().Add(-49 * time.Hour)
	if err = a.spool([]logstream.Event{event}); err != nil {
		t.Fatal(err)
	}
	if err = a.sendPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	files, _ = os.ReadDir(dir)
	if len(files) != 0 {
		t.Fatal("expired spool retained")
	}
}

// feedConn is a guest output feed: data, then an endless line.
type feedConn struct {
	data []byte
	read int64
}

func (c *feedConn) Read(p []byte) (int, error) {
	if len(c.data) > 0 {
		n := copy(p, c.data)
		c.data = c.data[n:]
		c.read += int64(n)
		return n, nil
	}
	for i := range p {
		p[i] = 'x'
	}
	c.read += int64(len(p))
	return len(p), nil
}

func (c *feedConn) SetReadDeadline(time.Time) error { return nil }

// A guest that sends a line without end is cut off at the frame cap, and the
// line is never read much further than that.
func TestOutputFeedLineIsBounded(t *testing.T) {
	a, err := New(t.TempDir(), "http://127.0.0.1:1", "secret", "worker-1")
	if err != nil {
		t.Fatal(err)
	}
	conn := &feedConn{}
	epoch, after := "", uint64(0)
	err = a.readFeed(context.Background(), conn, uuid.NewString(), &epoch, &after)
	if err == nil || err.Error() != "guest output frame too large" {
		t.Fatalf("err = %v", err)
	}
	if conn.read > maxGuestOutputFrame+128*1024 {
		t.Fatalf("read %d bytes for a %d-byte cap", conn.read, maxGuestOutputFrame)
	}
}
