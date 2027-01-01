package modelproxy

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

const proxyToken = "proxy-token-0123456789abcdef0123456789"

type relayCall struct {
	path, auth, sandbox, apiKey, cookie, body string
	header                                    http.Header
}

type harness struct {
	t     *testing.T
	proxy *Proxy
	relay *httptest.Server
	now   time.Time

	mu    sync.Mutex
	calls []relayCall
	addrs map[int]string // slot -> listener address
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, now: time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC), addrs: map[int]string{}}
	h.relay = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.calls = append(h.calls, relayCall{
			path: r.URL.Path, auth: r.Header.Get("Authorization"), sandbox: r.Header.Get(plane.SandboxIDHeader),
			apiKey: r.Header.Get("X-Api-Key"), cookie: r.Header.Get("Cookie"), body: string(body),
			header: r.Header.Clone(),
		})
		h.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {}\n\n")
	}))
	t.Cleanup(h.relay.Close)
	proxy, err := New(Config{
		RelayURL:    h.relay.URL,
		WorkerToken: "worker-token",
		Now:         func() time.Time { return h.now },
		Listen: func(slot int, address string) (net.Listener, error) {
			if address != "172.16.0.1:7081" {
				t.Fatalf("listen address = %s", address)
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return nil, err
			}
			h.mu.Lock()
			h.addrs[slot] = listener.Addr().String()
			h.mu.Unlock()
			return listener, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(proxy.Close)
	h.proxy = proxy
	return h
}

func (h *harness) grant() Grant {
	return Grant{Provider: "anthropic", Model: "claude-opus-5-5", Token: proxyToken, ExpiresAt: h.now.Add(time.Hour)}
}

func (h *harness) post(slot int, path string, header http.Header) (*http.Response, error) {
	h.mu.Lock()
	addr := h.addrs[slot]
	h.mu.Unlock()
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+path, strings.NewReader(`{"model":"claude-opus-5-5"}`))
	for k, v := range header {
		req.Header[k] = v
	}
	return http.DefaultClient.Do(req)
}

func bearer(token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}, "Anthropic-Version": {"2023-06-01"}, "Cookie": {"guest=1"}}
}

func TestProxyForwardsToTheRelayWithWorkerAuth(t *testing.T) {
	h := newHarness(t)
	if err := h.proxy.Bind("sbx-1", 3, h.grant()); err != nil {
		t.Fatal(err)
	}
	resp, err := h.post(3, "/v1/messages", bearer(proxyToken))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "message_start") {
		t.Fatalf("status %d body %q", resp.StatusCode, body)
	}
	if len(h.calls) != 1 {
		t.Fatalf("relay calls = %d", len(h.calls))
	}
	call := h.calls[0]
	if call.path != "/internal/model/anthropic/v1/messages" || call.auth != "Bearer worker-token" || call.sandbox != "sbx-1" {
		t.Errorf("relay call = %+v", call)
	}
	if call.apiKey != "" || call.cookie != "" || strings.Contains(call.auth, proxyToken) {
		t.Errorf("guest credentials reached the relay: %+v", call)
	}
	if call.body != `{"model":"claude-opus-5-5"}` {
		t.Errorf("body = %q", call.body)
	}
}

func TestProxyAcceptsTheTokenAsXAPIKey(t *testing.T) {
	h := newHarness(t)
	if err := h.proxy.Bind("sbx-1", 3, h.grant()); err != nil {
		t.Fatal(err)
	}
	resp, err := h.post(3, "/v1/messages/count_tokens", http.Header{"X-Api-Key": {proxyToken}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

// An OpenAI grant serves the Responses API (Codex, OpenCode) and passes on
// only that call's headers: no proxy token, cookie, or OpenAI account or
// billing header the guest set.
func TestProxyForwardsOpenAICallsWithOnlyTheirHeaders(t *testing.T) {
	h := newHarness(t)
	if err := h.proxy.Bind("sbx-1", 3, Grant{Provider: "openai", Model: "gpt-6.1-sol", Token: proxyToken, ExpiresAt: h.now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	header := bearer(proxyToken)
	header.Set("Session-Id", "s-1")
	header.Set("Originator", "codex_cli_rs")
	header.Set("X-Codex-Turn-State", "turn-1")
	header.Set("OpenAI-Organization", "org-guest")
	header.Set("ChatGPT-Account-Id", "acct-guest")
	resp, err := h.post(3, "/v1/responses", header)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(h.calls) != 1 {
		t.Fatalf("status %d, relay calls %d", resp.StatusCode, len(h.calls))
	}
	call := h.calls[0]
	if call.path != "/internal/model/openai/v1/responses" || call.auth != "Bearer worker-token" {
		t.Errorf("relay call = %+v", call)
	}
	for _, name := range []string{"Session-Id", "Originator", "X-Codex-Turn-State"} {
		if call.header.Get(name) == "" {
			t.Errorf("%s was not passed on", name)
		}
	}
	for _, name := range []string{"OpenAI-Organization", "ChatGPT-Account-Id", "Cookie", "X-Api-Key", "Anthropic-Version"} {
		if call.header.Get(name) != "" {
			t.Errorf("%s reached the relay", name)
		}
	}

	// The Messages API isn't OpenAI's: refused, in OpenAI's error shape.
	resp, err = h.post(3, "/v1/messages", bearer(proxyToken))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || !strings.HasPrefix(string(body), `{"error":`) || len(h.calls) != 1 {
		t.Fatalf("status %d body %s, relay calls %d", resp.StatusCode, body, len(h.calls))
	}
}

// A DeepSeek grant serves both of DeepSeek's APIs: OpenAI-style (Codex,
// OpenCode) and Anthropic-style under anthropic/ (Claude Code).
func TestProxyServesDeepSeeksTwoAPIs(t *testing.T) {
	h := newHarness(t)
	if err := h.proxy.Bind("sbx-1", 3, Grant{Provider: "deepseek", Model: "deepseek-flash", Token: proxyToken, ExpiresAt: h.now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/responses", "/chat/completions", "/anthropic/v1/messages?beta=true"} {
		resp, err := h.post(3, path, bearer(proxyToken))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", path, resp.StatusCode)
		}
	}
	want := []string{"/internal/model/deepseek/responses", "/internal/model/deepseek/chat/completions", "/internal/model/deepseek/anthropic/v1/messages"}
	for i, call := range h.calls {
		if call.path != want[i] {
			t.Errorf("call %d path = %s, want %s", i, call.path, want[i])
		}
	}
	if got := h.calls[2].header.Get("Anthropic-Version"); got != "2023-06-01" {
		t.Errorf("Anthropic-Version on DeepSeek's Anthropic API = %q", got)
	}
	resp, err := h.post(3, "/v1/messages", bearer(proxyToken))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || len(h.calls) != 3 {
		t.Fatalf("Anthropic's own path on DeepSeek: status %d, relay calls %d", resp.StatusCode, len(h.calls))
	}
}

func TestProxyRefuses(t *testing.T) {
	cases := []struct {
		name   string
		path   string
		header http.Header
		status int
	}{
		{"no token", "/v1/messages", http.Header{}, http.StatusUnauthorized},
		{"wrong token", "/v1/messages", bearer("proxy-token-wrong-wrong-wrong-wrong-wr"), http.StatusUnauthorized},
		{"other path", "/v1/models", bearer(proxyToken), http.StatusNotFound},
		{"other query", "/v1/messages?debug=1", bearer(proxyToken), http.StatusNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			if err := h.proxy.Bind("sbx-1", 3, h.grant()); err != nil {
				t.Fatal(err)
			}
			resp, err := h.post(3, c.path, c.header)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != c.status || len(h.calls) != 0 {
				t.Fatalf("status %d (want %d), relay calls %d", resp.StatusCode, c.status, len(h.calls))
			}
		})
	}
}

func TestUnbindClosesTheListener(t *testing.T) {
	h := newHarness(t)
	if err := h.proxy.Bind("sbx-1", 3, h.grant()); err != nil {
		t.Fatal(err)
	}
	h.proxy.Unbind("sbx-1")
	if resp, err := h.post(3, "/v1/messages", bearer(proxyToken)); err == nil {
		resp.Body.Close()
		t.Fatalf("request after unbind got %d", resp.StatusCode)
	}
}

// A pausing sandbox detaches its grant: the old slot stops answering, and
// the same grant (same token) binds again on the slot it resumes on, until
// it expires.
func TestDetachKeepsTheGrantForTheNextSlot(t *testing.T) {
	h := newHarness(t)
	if err := h.proxy.Bind("sbx-1", 3, h.grant()); err != nil {
		t.Fatal(err)
	}
	grant, ok := h.proxy.Detach("sbx-1")
	if !ok || grant != h.grant() {
		t.Fatalf("detached grant = %+v, %v; want the bound grant", grant, ok)
	}
	if resp, err := h.post(3, "/v1/messages", bearer(proxyToken)); err == nil {
		resp.Body.Close()
		t.Fatalf("request after detach got %d", resp.StatusCode)
	}
	if _, ok := h.proxy.Detach("sbx-1"); ok {
		t.Fatal("a second detach returned a grant")
	}

	if err := h.proxy.Bind("sbx-1", 5, grant); err != nil {
		t.Fatal(err)
	}
	resp, err := h.post(5, "/v1/messages", bearer(proxyToken))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(h.calls) != 1 {
		t.Fatalf("after rebind: status %d, relay calls %d", resp.StatusCode, len(h.calls))
	}

	h.proxy.Unbind("sbx-1")
	h.now = h.now.Add(2 * time.Hour)
	if err := h.proxy.Bind("sbx-1", 5, grant); err == nil {
		t.Fatal("an expired detached grant bound again")
	}
}

func TestExpiredGrantIsRefused(t *testing.T) {
	h := newHarness(t)
	if err := h.proxy.Bind("sbx-1", 3, h.grant()); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(2 * time.Hour)
	resp, err := h.post(3, "/v1/messages", bearer(proxyToken))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || len(h.calls) != 0 {
		t.Fatalf("status %d, relay calls %d", resp.StatusCode, len(h.calls))
	}
}

func TestBindReclaimsASlotFromAnotherSandbox(t *testing.T) {
	h := newHarness(t)
	if err := h.proxy.Bind("old", 3, h.grant()); err != nil {
		t.Fatal(err)
	}
	if err := h.proxy.Bind("new", 3, h.grant()); err != nil {
		t.Fatal(err)
	}
	h.proxy.mu.Lock()
	_, oldStillBound := h.proxy.bindings["old"]
	h.proxy.mu.Unlock()
	if oldStillBound {
		t.Fatal("old sandbox kept its binding on a reused slot")
	}
}

func TestGrantValidation(t *testing.T) {
	now := time.Now()
	for _, provider := range []string{"anthropic", "openai", "deepseek"} {
		good := Grant{Provider: provider, Model: "m", Token: proxyToken, ExpiresAt: now.Add(time.Hour)}
		if err := good.Validate(now); err != nil {
			t.Fatalf("%s: %v", provider, err)
		}
	}
	for name, g := range map[string]Grant{
		"other provider": {Provider: "mistral", Model: "m", Token: proxyToken, ExpiresAt: now.Add(time.Hour)},
		"short token":    {Provider: "anthropic", Model: "m", Token: "short", ExpiresAt: now.Add(time.Hour)},
		"no model":       {Provider: "anthropic", Token: proxyToken, ExpiresAt: now.Add(time.Hour)},
		"expired":        {Provider: "anthropic", Model: "m", Token: proxyToken, ExpiresAt: now.Add(-time.Minute)},
		"too long":       {Provider: "anthropic", Model: "m", Token: proxyToken, ExpiresAt: now.Add(48 * time.Hour)},
	} {
		if err := g.Validate(now); !errors.Is(err, ErrInvalidGrant) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
