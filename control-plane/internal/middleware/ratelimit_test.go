package middleware

import (
	"testing"
	"time"
)

// An account gets its burst at once, then the rate; each account has its own
// bucket.
func TestRateLimiterBurstThenRate(t *testing.T) {
	l := newRateLimiter(2, 3)
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		if ok, _ := l.allow("a"); !ok {
			t.Fatalf("request %d of the burst refused", i+1)
		}
	}
	ok, wait := l.allow("a")
	if ok || wait != 500*time.Millisecond {
		t.Fatalf("over the burst: ok=%v wait=%v, want refused and 500ms", ok, wait)
	}
	if ok, _ := l.allow("b"); !ok {
		t.Fatal("another account was limited by the first one's requests")
	}
	now = now.Add(500 * time.Millisecond)
	if ok, _ := l.allow("a"); !ok {
		t.Fatal("a token after 500ms at 2/s was refused")
	}
	if ok, _ := l.allow("a"); ok {
		t.Fatal("a second token appeared without time passing")
	}
	// Refilled to the burst, never beyond it.
	now = now.Add(time.Hour)
	for i := 0; i < 3; i++ {
		if ok, _ := l.allow("a"); !ok {
			t.Fatalf("refilled request %d refused", i+1)
		}
	}
	if ok, _ := l.allow("a"); ok {
		t.Fatal("the bucket refilled past its burst")
	}
}

func TestRateLimiterOffAtZero(t *testing.T) {
	if newRateLimiter(0, 100) != nil || newRateLimiter(-1, 100) != nil {
		t.Fatal("a rate of 0 or less should mean no limiter")
	}
}

// Pruning drops buckets that are full again and keeps the ones still draining.
func TestRateLimiterPrunesOnlyFullBuckets(t *testing.T) {
	l := newRateLimiter(1, 2)
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	l.allow("idle")
	now = now.Add(10 * time.Second)
	l.allow("busy")
	l.mu.Lock()
	l.pruneLocked(now)
	_, idle := l.buckets["idle"]
	_, busy := l.buckets["busy"]
	l.mu.Unlock()
	if idle || !busy {
		t.Fatalf("after pruning: idle kept=%v, busy kept=%v; want false, true", idle, busy)
	}
}
