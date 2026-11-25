package middleware

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// rateLimiter is a token bucket per account: an account can make up to burst
// requests at once, then rate per second, the bucket refilling continuously.
// Buckets live in this control plane's memory; several control planes would
// each allow the full rate.
type rateLimiter struct {
	rate  float64 // tokens added per second
	burst float64 // bucket size
	now   func() time.Time

	mu      sync.Mutex
	buckets map[string]*tokenBucket
	calls   int
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

// pruneEvery is how many allow calls pass between drops of idle buckets.
const pruneEvery = 4096

// newRateLimiter returns a limiter, or nil (no limit) for a rate of 0 or less.
// A burst below 1 is taken as 1 so a request can ever pass.
func newRateLimiter(rate float64, burst int) *rateLimiter {
	if rate <= 0 {
		return nil
	}
	return &rateLimiter{
		rate:    rate,
		burst:   math.Max(1, float64(burst)),
		now:     time.Now,
		buckets: make(map[string]*tokenBucket),
	}
}

// allow takes a token for account. Without one it returns false and how long
// until the next token.
func (l *rateLimiter) allow(account string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.calls++
	if l.calls%pruneEvery == 0 {
		l.pruneLocked(now)
	}
	b, ok := l.buckets[account]
	if !ok {
		b = &tokenBucket{tokens: l.burst, last: now}
		l.buckets[account] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = math.Min(l.burst, b.tokens+elapsed*l.rate)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	wait := time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
	return false, wait
}

// pruneLocked drops buckets idle long enough to be full again: a new bucket
// starts full, so forgetting them changes nothing.
func (l *rateLimiter) pruneLocked(now time.Time) {
	full := time.Duration(l.burst / l.rate * float64(time.Second))
	for account, b := range l.buckets {
		if now.Sub(b.last) >= full {
			delete(l.buckets, account)
		}
	}
}

// writeRateLimited answers a request over the account's rate with 429, the
// API's error shape, and Retry-After in whole seconds.
func writeRateLimited(w http.ResponseWriter, requestID string, wait time.Duration) {
	seconds := int(math.Ceil(wait.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(struct {
		Status    string `json:"status"`
		Code      string `json:"code"`
		Message   string `json:"message"`
		RequestID string `json:"request_id,omitempty"`
	}{"error", "rate_limited", fmt.Sprintf("too many requests from this account; retry after %d s", seconds), requestID})
}
