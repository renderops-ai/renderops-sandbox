package worker

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPortProxyForwardsThroughResolvedSandboxSlot(t *testing.T) {
	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/app/assets.js?q=1" {
			t.Fatalf("guest request URI=%q", r.URL.RequestURI())
		}
		if r.Host != "3000-sandbox.example.com" {
			t.Fatalf("guest host=%q", r.Host)
		}
		_, _ = w.Write([]byte("guest response"))
	}))
	defer guest.Close()

	server := NewServer(&fakeSessionService{}, "worker-secret")
	server.dialer = fixedDialer{address: strings.TrimPrefix(guest.URL, "http://")}
	request := httptest.NewRequest(http.MethodGet, "/worker/sandbox/sandbox-1/ports/3000/app/assets.js?q=1", nil)
	request.Header.Set("X-Worker-Token", "worker-secret")
	request.Header.Set("X-Forwarded-Host", "3000-sandbox.example.com")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Body.String() != "guest response" {
		t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
	}
}
