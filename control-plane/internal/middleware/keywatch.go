package middleware

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/renderops-ai/renderops-sandbox/db/platform"
)

// keyWatchStore is where key monitoring writes (platform.Client); an
// AuthResolver that also implements it gets monitoring in Auth.
type keyWatchStore interface {
	InsertSecurityEvent(ctx context.Context, e platform.SecurityEvent) error
	TouchAPIKeyIP(ctx context.Context, apiKeyID, ip string) (fresh bool, addresses int, err error)
}

// keyPrefixLength is how much of a key a security event keeps: enough to
// recognise it ("ro_live_ab12"), far too little to use it.
const keyPrefixLength = 12

const (
	failureWindow    = 10 * time.Minute
	failuresPerIP    = 50 // written per address per window; the rest only counted
	touchEvery       = time.Minute
	keyWatchMapLimit = 10000
	keyWatchTimeout  = 5 * time.Second
)

// keyWatch records failed API key auth and a key's first use from a new
// address in security_events / api_key_ips, for the admin page. Writes are
// asynchronous and rate-capped; failures to write are logged once in a while.
type keyWatch struct {
	store keyWatchStore
	now   func() time.Time
	// async runs a write; tests make it synchronous.
	async func(func())

	mu       sync.Mutex
	failures map[string]*failureCount // by address
	touched  map[string]time.Time     // "keyID|ip" → last write
}

type failureCount struct {
	start time.Time
	n     int
}

func newKeyWatch(store keyWatchStore) *keyWatch {
	return &keyWatch{
		store:    store,
		now:      time.Now,
		async:    func(f func()) { go f() },
		failures: map[string]*failureCount{},
		touched:  map[string]time.Time{},
	}
}

// keyPrefix is the part of a presented key a security event may keep. Only
// keys with the API key prefix are kept at all: other bearer tokens are
// session tokens and leave no trace.
func keyPrefix(key string) string {
	if !strings.HasPrefix(key, "ro_live_") {
		return "(not an API key)"
	}
	if len(key) > keyPrefixLength {
		key = key[:keyPrefixLength]
	}
	return key
}

// ClientIP is the address a request came from: behind our own proxy (a
// private or loopback peer) it is the last X-Forwarded-For entry, the one
// the proxy appended; otherwise the peer itself.
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer := net.ParseIP(host)
	if peer != nil && (peer.IsLoopback() || peer.IsPrivate()) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if last := strings.TrimSpace(parts[len(parts)-1]); net.ParseIP(last) != nil {
				return last
			}
		}
	}
	return host
}

// failed records a refused API key: at most failuresPerIP per address per
// failureWindow are written.
func (k *keyWatch) failed(r *http.Request, key, reason string) {
	ip := ClientIP(r)
	if !k.countFailure(ip) {
		return
	}
	event := platform.SecurityEvent{
		Kind:      "api_key.auth_failed",
		Severity:  "warn",
		IP:        ip,
		UserAgent: truncate(r.UserAgent(), 300),
		Subject:   keyPrefix(key),
		Detail:    map[string]any{"reason": reason, "path": truncate(r.URL.Path, 100)},
	}
	k.async(func() {
		ctx, cancel := context.WithTimeout(context.Background(), keyWatchTimeout)
		defer cancel()
		if err := k.store.InsertSecurityEvent(ctx, event); err != nil {
			slog.Warn("key watch: auth failure not recorded", "err", err)
		}
	})
}

// countFailure counts one failure for ip and reports whether to write it.
func (k *keyWatch) countFailure(ip string) bool {
	now := k.now()
	k.mu.Lock()
	defer k.mu.Unlock()
	f := k.failures[ip]
	if f == nil || now.Sub(f.start) >= failureWindow {
		if len(k.failures) >= keyWatchMapLimit {
			k.failures = map[string]*failureCount{}
		}
		f = &failureCount{start: now}
		k.failures[ip] = f
	}
	f.n++
	return f.n <= failuresPerIP
}

// used notes where a key was used from (at most once a minute per key and
// address); a key's first use from an address other than its first is a
// security event.
func (k *keyWatch) used(r *http.Request, record platform.KeyRecord) {
	ip := ClientIP(r)
	if ip == "" || !k.shouldTouch(record.ID+"|"+ip) {
		return
	}
	userAgent := truncate(r.UserAgent(), 300)
	k.async(func() {
		ctx, cancel := context.WithTimeout(context.Background(), keyWatchTimeout)
		defer cancel()
		fresh, addresses, err := k.store.TouchAPIKeyIP(ctx, record.ID, ip)
		if err != nil {
			slog.Warn("key watch: key address not recorded", "err", err)
			return
		}
		if !fresh || addresses <= 1 {
			return
		}
		if err := k.store.InsertSecurityEvent(ctx, platform.SecurityEvent{
			Kind:      "api_key.new_ip",
			Severity:  "warn",
			UserID:    record.UserID,
			APIKeyID:  record.ID,
			IP:        ip,
			UserAgent: userAgent,
			Detail:    map[string]any{"addresses": addresses},
		}); err != nil {
			slog.Warn("key watch: new address not recorded", "err", err)
		}
	})
}

func (k *keyWatch) shouldTouch(key string) bool {
	now := k.now()
	k.mu.Lock()
	defer k.mu.Unlock()
	if last, ok := k.touched[key]; ok && now.Sub(last) < touchEvery {
		return false
	}
	if len(k.touched) >= keyWatchMapLimit {
		k.touched = map[string]time.Time{}
	}
	k.touched[key] = now
	return true
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
