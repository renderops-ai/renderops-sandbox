package modelrelay

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/renderops-ai/renderops-sandbox/db/platform"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

const (
	workerToken = "worker-token"
	sandboxID   = "sbx-1"
	ownerID     = "user-1"
)

// seal encrypts like the platform does (see internal/secrets).
func seal(t *testing.T, key []byte, userID, kind string, values map[string]string) string {
	t.Helper()
	plain, _ := json.Marshal(values)
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	return "v1:" + base64.StdEncoding.EncodeToString(append(nonce, gcm.Seal(nil, nonce, plain, []byte("secrets:"+userID+":"+kind))...))
}

type fakeStore struct {
	sandbox platform.ModelSandboxRef
	found   bool
	kind    string // the kind of the one saved secret
	secret  string
	// byKind holds more saved secrets, one per kind; rows more still, in
	// order (several of a kind); err fails every read.
	byKind map[string]string
	rows   []platform.StoredSecret
	err    error
}

func (f fakeStore) ModelSandbox(_ context.Context, id string) (platform.ModelSandboxRef, bool, error) {
	return f.sandbox, f.found && id == f.sandbox.ID, nil
}

func (f fakeStore) ProviderSecrets(_ context.Context, userID string, kinds []string) ([]platform.StoredSecret, error) {
	if f.err != nil {
		return nil, f.err
	}
	if userID != ownerID {
		return nil, nil
	}
	var out []platform.StoredSecret
	if f.secret != "" && slices.Contains(kinds, f.kind) {
		out = append(out, platform.StoredSecret{ID: "s-" + f.kind, Kind: f.kind, Ciphertext: f.secret})
	}
	for _, kind := range kinds {
		if s, ok := f.byKind[kind]; ok {
			out = append(out, platform.StoredSecret{ID: "s-" + kind, Kind: kind, Ciphertext: s})
		}
	}
	for _, r := range f.rows {
		if slices.Contains(kinds, r.Kind) {
			out = append(out, r)
		}
	}
	return out, nil
}

type setup struct {
	relay    *Relay
	upstream *httptest.Server
	seen     *http.Request
	seenBody string
}

func newSetup(t *testing.T, state string, values map[string]string) *setup {
	t.Helper()
	return newSetupFor(t, state, "anthropic", values)
}

// newSetupFor saves values as the owner's kind secret ("UPSTREAM" in a value
// becomes the fake provider's URL).
func newSetupFor(t *testing.T, state, kind string, values map[string]string) *setup {
	t.Helper()
	s := &setup{}
	s.upstream = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.seen = r.Clone(context.Background())
		body, _ := io.ReadAll(r.Body)
		s.seenBody = string(body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {}\n\n")
	}))
	t.Cleanup(s.upstream.Close)
	key := make([]byte, 32)
	store := fakeStore{sandbox: platform.ModelSandboxRef{ID: sandboxID, State: state, UserID: ownerID}, found: true, kind: kind}
	if values != nil {
		for k, v := range values {
			values[k] = strings.ReplaceAll(v, "UPSTREAM", s.upstream.URL)
		}
		store.secret = seal(t, key, ownerID, kind, values)
	}
	s.relay = New(store, key, workerToken)
	s.relay.transport = s.upstream.Client().Transport
	return s
}

func foundry() map[string]string {
	return map[string]string{
		"ANTHROPIC_FOUNDRY_BASE_URL": "UPSTREAM/anthropic",
		"ANTHROPIC_FOUNDRY_API_KEY":  "real-provider-key",
		"ANTHROPIC_MODEL":            "claude-opus-5-5",
	}
}

func relayRequest(token, path, model string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, plane.RouteModelRelay+path, strings.NewReader(`{"model":"`+model+`","max_tokens":5}`))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	r.Header.Set(plane.SandboxIDHeader, sandboxID)
	r.Header.Set("Anthropic-Version", "2023-06-01")
	r.Header.Set("X-Api-Key", "guest-supplied")
	r.Header.Set("Cookie", "guest=1")
	return r
}

func TestRelayForwardsWithTheSavedKeyOnly(t *testing.T) {
	s := newSetup(t, "active", foundry())
	w := httptest.NewRecorder()
	s.relay.ServeHTTP(w, relayRequest(workerToken, "anthropic/v1/messages", "claude-opus-5-5"))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "message_start") {
		t.Fatalf("status %d body %q", w.Code, w.Body.String())
	}
	if s.seen == nil || s.seen.URL.Path != "/anthropic/v1/messages" {
		t.Fatalf("upstream path = %v", s.seen)
	}
	if got := s.seen.Header.Get("X-Api-Key"); got != "real-provider-key" {
		t.Errorf("upstream x-api-key = %q", got)
	}
	for _, leaked := range []string{"Authorization", plane.SandboxIDHeader, "Cookie"} {
		if s.seen.Header.Get(leaked) != "" {
			t.Errorf("%s reached the provider", leaked)
		}
	}
	if s.seen.Header.Get("Anthropic-Version") != "2023-06-01" || !strings.Contains(s.seenBody, `"max_tokens":5`) {
		t.Errorf("headers or body not forwarded: %v %q", s.seen.Header, s.seenBody)
	}
}

func TestRelayRefuses(t *testing.T) {
	cases := []struct {
		name   string
		state  string
		values map[string]string
		req    *http.Request
		status int
	}{
		{"no worker token", "active", foundry(), relayRequest("", "anthropic/v1/messages", "claude-opus-5-5"), http.StatusUnauthorized},
		{"wrong worker token", "active", foundry(), relayRequest("nope", "anthropic/v1/messages", "claude-opus-5-5"), http.StatusUnauthorized},
		{"paused sandbox", "paused", foundry(), relayRequest(workerToken, "anthropic/v1/messages", "claude-opus-5-5"), http.StatusForbidden},
		{"no saved secret", "active", nil, relayRequest(workerToken, "anthropic/v1/messages", "claude-opus-5-5"), http.StatusForbidden},
		{"another model", "active", foundry(), relayRequest(workerToken, "anthropic/v1/messages", "claude-haiku-5-5"), http.StatusBadRequest},
		{"another path", "active", foundry(), relayRequest(workerToken, "anthropic/v1/models", "claude-opus-5-5"), http.StatusNotFound},
		{"openai's chat completions", "active", foundry(), relayRequest(workerToken, "openai/v1/chat/completions", "claude-opus-5-5"), http.StatusNotFound},
		{"unknown provider", "active", foundry(), relayRequest(workerToken, "mistral/v1/chat/completions", "claude-opus-5-5"), http.StatusNotFound},
		{"other query", "active", foundry(), relayRequest(workerToken, "anthropic/v1/messages?x=1", "claude-opus-5-5"), http.StatusNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newSetup(t, c.state, c.values)
			w := httptest.NewRecorder()
			s.relay.ServeHTTP(w, c.req)
			if w.Code != c.status {
				t.Fatalf("status = %d, want %d (%s)", w.Code, c.status, w.Body.String())
			}
			if s.seen != nil {
				t.Fatal("a refused request reached the provider")
			}
			var body struct {
				Type  string `json:"type"`
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Error.Message == "" {
				t.Fatalf("not an API error: %s", w.Body.String())
			}
			// Anthropic calls (and worker auth, before a call is known) get
			// Anthropic's error shape.
			anthropic := strings.HasPrefix(c.req.URL.Path, plane.RouteModelRelay+"anthropic/") || c.status == http.StatusUnauthorized
			if anthropic && body.Type != "error" {
				t.Fatalf("not an Anthropic-style error: %s", w.Body.String())
			}
		})
	}
}

// An OpenAI key goes to OpenAI as a bearer token, on the saved base URL (which
// includes /v1), with only the Responses call's own headers.
func TestRelayForwardsOpenAIWithABearerKey(t *testing.T) {
	s := newSetupFor(t, "active", "openai", map[string]string{
		"OPENAI_API_KEY": "real-openai-key", "OPENAI_BASE_URL": "UPSTREAM/v1", "OPENAI_MODEL": "gpt-6.1-sol",
	})
	req := relayRequest(workerToken, "openai/v1/responses", "gpt-6.1-sol")
	req.Header.Set("Session-Id", "s-1")
	req.Header.Set("OpenAI-Organization", "org-guest")
	w := httptest.NewRecorder()
	s.relay.ServeHTTP(w, req)
	if w.Code != http.StatusOK || s.seen == nil {
		t.Fatalf("status %d body %s", w.Code, w.Body)
	}
	if s.seen.URL.Path != "/v1/responses" {
		t.Errorf("upstream path = %s", s.seen.URL.Path)
	}
	if got := s.seen.Header.Get("Authorization"); got != "Bearer real-openai-key" {
		t.Errorf("upstream Authorization = %q", got)
	}
	if s.seen.Header.Get("Session-Id") != "s-1" {
		t.Error("Session-Id was not passed on")
	}
	for _, leaked := range []string{"X-Api-Key", "OpenAI-Organization", "Cookie", "Anthropic-Version", plane.SandboxIDHeader} {
		if s.seen.Header.Get(leaked) != "" {
			t.Errorf("%s reached OpenAI", leaked)
		}
	}
}

// A DeepSeek key serves DeepSeek's OpenAI-style API and its Anthropic API
// (Claude Code), both with the key as a bearer token and the default model.
func TestRelayForwardsDeepSeeksTwoAPIs(t *testing.T) {
	for path, want := range map[string]string{
		"deepseek/responses":             "/responses",
		"deepseek/chat/completions":      "/chat/completions",
		"deepseek/anthropic/v1/messages": "/anthropic/v1/messages",
	} {
		s := newSetupFor(t, "active", "deepseek", map[string]string{"DEEPSEEK_API_KEY": "real-ds-key", "DEEPSEEK_BASE_URL": "UPSTREAM"})
		w := httptest.NewRecorder()
		s.relay.ServeHTTP(w, relayRequest(workerToken, path, DefaultDeepSeekModel))
		if w.Code != http.StatusOK || s.seen == nil {
			t.Fatalf("%s: status %d body %s", path, w.Code, w.Body)
		}
		if s.seen.URL.Path != want || s.seen.Header.Get("Authorization") != "Bearer real-ds-key" || s.seen.Header.Get("X-Api-Key") != "" {
			t.Errorf("%s: upstream %s, auth %q, x-api-key %q", path, s.seen.URL.Path,
				s.seen.Header.Get("Authorization"), s.seen.Header.Get("X-Api-Key"))
		}
		if anthropic := strings.Contains(path, "anthropic/"); anthropic != (s.seen.Header.Get("Anthropic-Version") != "") {
			t.Errorf("%s: Anthropic-Version = %q", path, s.seen.Header.Get("Anthropic-Version"))
		}
	}
}

// OpenAI-style calls are refused in OpenAI's error shape, naming the provider
// whose key is missing.
func TestRelayRefusesOpenAICallsInOpenAIsShape(t *testing.T) {
	s := newSetupFor(t, "active", "openai", map[string]string{"OPENAI_API_KEY": "k", "OPENAI_BASE_URL": "UPSTREAM/v1", "OPENAI_MODEL": "gpt-6.1-sol"})
	w := httptest.NewRecorder()
	s.relay.ServeHTTP(w, relayRequest(workerToken, "openai/v1/responses", "gpt-5.5"))
	var body map[string]any
	if w.Code != http.StatusBadRequest || json.Unmarshal(w.Body.Bytes(), &body) != nil || body["type"] != nil || body["error"] == nil {
		t.Fatalf("wrong model: status %d body %s", w.Code, w.Body)
	}

	s = newSetupFor(t, "active", "openai", nil)
	w = httptest.NewRecorder()
	s.relay.ServeHTTP(w, relayRequest(workerToken, "openai/v1/responses", "gpt-6.1-sol"))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "no usable OpenAI credentials") {
		t.Fatalf("no key: status %d body %s", w.Code, w.Body)
	}
}

// unwrapOnly is a writer like the request logger's: it can be unwrapped but
// has no Flush of its own.
type unwrapOnly struct{ http.ResponseWriter }

func (u unwrapOnly) Unwrap() http.ResponseWriter { return u.ResponseWriter }

// A streamed reply reaches the agent event by event, even through a wrapping
// writer: the first event arrives while the provider is still answering.
func TestRelayStreamsThroughAWrappedWriter(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {}\n\n")
		http.NewResponseController(w).Flush()
		<-release
		_, _ = io.WriteString(w, "event: message_stop\ndata: {}\n\n")
	}))
	defer upstream.Close()
	key := make([]byte, 32)
	store := fakeStore{sandbox: platform.ModelSandboxRef{ID: sandboxID, State: "active", UserID: ownerID}, found: true, kind: "anthropic",
		secret: seal(t, key, ownerID, "anthropic", map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": upstream.URL})}
	relay := New(store, key, workerToken)
	relay.transport = upstream.Client().Transport
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relay.ServeHTTP(unwrapOnly{w}, r)
	}))
	defer front.Close()
	// Deferred after front.Close, so it runs first: closing the front server
	// waits for the relayed request, which waits for the provider's release.
	defer close(release)

	req := relayRequest(workerToken, "anthropic/v1/messages", DefaultAnthropicModel)
	req.RequestURI = ""
	req.URL, _ = url.Parse(front.URL + plane.RouteModelRelay + "anthropic/v1/messages")
	// Unflushed, even the reply's headers are held back, so the request itself
	// is timed too.
	first := make(chan string, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			first <- "error: " + err.Error()
			return
		}
		defer resp.Body.Close()
		line, _ := bufio.NewReader(resp.Body).ReadString('\n')
		first <- line
	}()
	select {
	case line := <-first:
		if !strings.HasPrefix(line, "event: message_start") {
			t.Fatalf("first line = %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first event was held back until the reply ended")
	}
}

func TestOpenAIAndDeepSeekCredentials(t *testing.T) {
	openai, err := OpenAICredentials(map[string]string{"OPENAI_API_KEY": "k"})
	if err != nil || openai.BaseURL != "https://api.openai.com/v1" || openai.Model != DefaultOpenAIModel || openai.Provider != "openai" {
		t.Fatalf("openai = %+v, %v", openai, err)
	}
	deepseek, err := DeepSeekCredentials(map[string]string{"DEEPSEEK_API_KEY": "k", "DEEPSEEK_MODEL": "deepseek-v4-pro"})
	if err != nil || deepseek.BaseURL != "https://api.deepseek.com" || deepseek.Model != "deepseek-v4-pro" || deepseek.Provider != "deepseek" {
		t.Fatalf("deepseek = %+v, %v", deepseek, err)
	}
	if _, err := OpenAICredentials(map[string]string{"OPENAI_API_KEY": "k", "OPENAI_BASE_URL": "http://insecure/v1"}); err == nil {
		t.Fatal("accepted a non-https base URL")
	}
	if _, err := DeepSeekCredentials(map[string]string{"OPENAI_API_KEY": "k"}); err != ErrNoCredentials {
		t.Fatalf("err = %v, want ErrNoCredentials", err)
	}
	if u, _ := openai.upstream("v1/responses"); u.String() != "https://api.openai.com/v1/responses" {
		t.Errorf("openai upstream = %s", u)
	}
	if u, _ := deepseek.upstream("anthropic/v1/messages"); u.String() != "https://api.deepseek.com/anthropic/v1/messages" {
		t.Errorf("deepseek upstream = %s", u)
	}
}

func TestAnthropicCredentials(t *testing.T) {
	direct, err := AnthropicCredentials(map[string]string{"ANTHROPIC_API_KEY": "k"})
	if err != nil || direct.BaseURL != "https://api.anthropic.com" || direct.Model != DefaultAnthropicModel {
		t.Fatalf("direct = %+v, %v", direct, err)
	}
	if _, err := AnthropicCredentials(map[string]string{"ANTHROPIC_FOUNDRY_API_KEY": "k", "ANTHROPIC_FOUNDRY_BASE_URL": "http://insecure"}); err == nil {
		t.Fatal("accepted a non-https base URL")
	}
	if _, err := AnthropicCredentials(map[string]string{"OPENAI_API_KEY": "k"}); err != ErrNoCredentials {
		t.Fatalf("err = %v, want ErrNoCredentials", err)
	}
}
