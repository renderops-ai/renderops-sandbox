package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/db/platform"
)

type fakeWatchStore struct {
	events  []platform.SecurityEvent
	ips     map[string]map[string]bool // key → addresses
	touches int
}

func (f *fakeWatchStore) InsertSecurityEvent(_ context.Context, e platform.SecurityEvent) error {
	f.events = append(f.events, e)
	return nil
}

func (f *fakeWatchStore) TouchAPIKeyIP(_ context.Context, keyID, ip string) (bool, int, error) {
	f.touches++
	if f.ips == nil {
		f.ips = map[string]map[string]bool{}
	}
	if f.ips[keyID] == nil {
		f.ips[keyID] = map[string]bool{}
	}
	if f.ips[keyID][ip] {
		return false, 0, nil
	}
	f.ips[keyID][ip] = true
	return true, len(f.ips[keyID]), nil
}

func newTestWatch(store *fakeWatchStore, now *time.Time) *keyWatch {
	k := newKeyWatch(store)
	k.async = func(f func()) { f() }
	k.now = func() time.Time { return *now }
	return k
}

func request(remote, xff string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/session", nil)
	r.RemoteAddr = remote
	if xff != "" {
		r.Header.Set("X-Forwarded-For", xff)
	}
	r.Header.Set("User-Agent", "curl/8")
	return r
}

func TestClientIPTrustsOnlyOurProxy(t *testing.T) {
	cases := []struct{ remote, xff, want string }{
		{"172.18.0.5:4000", "198.51.100.7", "198.51.100.7"},          // through Caddy
		{"172.18.0.5:4000", "6.6.6.6, 198.51.100.7", "198.51.100.7"}, // spoofed first hop ignored
		{"203.0.113.9:5000", "10.0.0.1", "203.0.113.9"},              // public peer: its header is not trusted
		{"127.0.0.1:1", "", "127.0.0.1"},                             // no header
		{"172.18.0.5:4000", "not-an-ip", "172.18.0.5"},               // junk header
	}
	for _, c := range cases {
		if got := ClientIP(request(c.remote, c.xff)); got != c.want {
			t.Errorf("ClientIP(%s, %q) = %s, want %s", c.remote, c.xff, got, c.want)
		}
	}
}

func TestKeyPrefixNeverKeepsAKey(t *testing.T) {
	if got := keyPrefix("ro_live_0123456789abcdef0123456789abcdef"); got != "ro_live_0123" {
		t.Fatalf("prefix = %q", got)
	}
	if got := keyPrefix("a-session-token-0123456789abcdef"); got != "(not an API key)" {
		t.Fatalf("session token kept: %q", got)
	}
}

func TestFailedAuthIsRecordedAndCapped(t *testing.T) {
	store := &fakeWatchStore{}
	now := time.Date(2026, 10, 18, 10, 0, 0, 0, time.UTC)
	k := newTestWatch(store, &now)
	key := "ro_live_00000000000000000000000000000000"
	for i := 0; i < failuresPerIP+10; i++ {
		k.failed(request("172.18.0.5:1", "203.0.113.9"), key, "invalid API key")
	}
	if len(store.events) != failuresPerIP {
		t.Fatalf("events = %d, want the cap %d", len(store.events), failuresPerIP)
	}
	e := store.events[0]
	if e.Kind != "api_key.auth_failed" || e.IP != "203.0.113.9" || e.Subject != "ro_live_0000" || e.UserAgent != "curl/8" {
		t.Fatalf("event = %+v", e)
	}
	for _, e := range store.events {
		if strings.Contains(e.Subject, key) || len(e.Subject) > keyPrefixLength {
			t.Fatalf("full key stored: %q", e.Subject)
		}
	}
	now = now.Add(failureWindow)
	k.failed(request("172.18.0.5:1", "203.0.113.9"), key, "invalid API key")
	if len(store.events) != failuresPerIP+1 {
		t.Fatal("a new window must record again")
	}
}

func TestNewAddressForAKey(t *testing.T) {
	store := &fakeWatchStore{}
	now := time.Date(2026, 10, 18, 10, 0, 0, 0, time.UTC)
	k := newTestWatch(store, &now)
	rec := platform.KeyRecord{ID: "k1", UserID: "u1"}

	k.used(request("172.18.0.5:1", "198.51.100.1"), rec) // first address: home, no event
	k.used(request("172.18.0.5:1", "198.51.100.1"), rec) // within a minute: not even written
	if len(store.events) != 0 || store.touches != 1 {
		t.Fatalf("events=%d touches=%d", len(store.events), store.touches)
	}
	k.used(request("172.18.0.5:1", "192.0.2.44"), rec) // second address: warn
	if len(store.events) != 1 || store.events[0].Kind != "api_key.new_ip" || store.events[0].IP != "192.0.2.44" ||
		store.events[0].APIKeyID != "k1" || store.events[0].Detail["addresses"] != 2 {
		t.Fatalf("events = %+v", store.events)
	}
	now = now.Add(touchEvery)
	k.used(request("172.18.0.5:1", "198.51.100.1"), rec) // known address again: touched, no event
	if store.touches != 3 || len(store.events) != 1 {
		t.Fatalf("touches=%d events=%d", store.touches, len(store.events))
	}
}
