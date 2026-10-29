package metering

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func TestReporterFlushWaitsForRecordedSamples(t *testing.T) {
	received := make(chan Batch, 1)
	client := NewClient("http://control-plane.internal", "token")
	client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var batch Batch
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
			return nil, err
		}
		received <- batch
		return &http.Response{
			StatusCode: http.StatusNoContent,
			Body:       io.NopCloser(bytes.NewReader(nil)),
			Header:     make(http.Header),
		}, nil
	})

	reporter := NewReporter(client, "worker-1")
	reporter.Record(Sample{SandboxID: "sandbox-1", Bucket: time.Now().UTC().Format(time.RFC3339)})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := reporter.Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}

	batch := <-received
	if len(batch.Samples) != 1 {
		t.Fatalf("got %d samples, want 1", len(batch.Samples))
	}
	if batch.Samples[0].WorkerID != "worker-1" {
		t.Fatalf("worker id = %q, want worker-1", batch.Samples[0].WorkerID)
	}

	if err := reporter.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

// Deletes that flush while a submit is in flight share the next submit.
func TestReporterQueuedFlushesShareOneSubmit(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	var batches []Batch
	client := NewClient("http://control-plane.internal", "token")
	client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var batch Batch
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
			return nil, err
		}
		mu.Lock()
		batches = append(batches, batch)
		first := len(batches) == 1
		mu.Unlock()
		if first {
			<-release
		}
		return &http.Response{
			StatusCode: http.StatusNoContent,
			Body:       io.NopCloser(bytes.NewReader(nil)),
			Header:     make(http.Header),
		}, nil
	})
	submits := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(batches)
	}

	reporter := NewReporter(client, "worker-1")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	bucket := time.Now().UTC().Truncate(time.Minute).Format(time.RFC3339)
	errs := make(chan error, 6)

	// The first delete's submit is held in flight...
	reporter.Record(Sample{SandboxID: "sandbox-0", Bucket: bucket})
	go func() { errs <- reporter.Flush(ctx) }()
	waitUntil(t, func() bool { return submits() == 1 })
	// ...while five more deletes each record their final usage and flush, in
	// that order, as the worker's exit path does.
	for i := 1; i <= 5; i++ {
		reporter.Record(Sample{SandboxID: fmt.Sprintf("sandbox-%d", i), Bucket: bucket})
		go func() { errs <- reporter.Flush(ctx) }()
		waitUntil(t, func() bool { return len(reporter.input) == 2*i })
	}
	close(release)
	for range 6 {
		if err := <-errs; err != nil {
			t.Fatalf("flush: %v", err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(batches) != 2 {
		t.Fatalf("got %d submits for 6 flushes, want 2", len(batches))
	}
	if got := len(batches[1].Samples); got != 5 {
		t.Fatalf("shared submit has %d samples, want all 5 queued", got)
	}
}

func waitUntil(t *testing.T, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(time.Millisecond)
	}
}
