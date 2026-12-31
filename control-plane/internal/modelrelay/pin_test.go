package modelrelay

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/secrets"
	"github.com/renderops-ai/renderops-sandbox/db/platform"
)

// A sandbox whose grant named a key sends its calls to that key only: never
// to another key that saved the same model, and not to any key at all once
// the named one is gone. Without a pin the first key that saved the model
// answers, as before.
func TestRelayUsesOnlyThePinnedKey(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "{}")
	}))
	t.Cleanup(upstream.Close)
	to, _ := url.Parse(upstream.URL)
	key := make([]byte, 32)
	sealed := func(kind string, values map[string]string) string { return seal(t, key, ownerID, kind, values) }
	// claude-opus-5-5 is saved on both keys; the Anthropic key is first.
	rows := []platform.StoredSecret{
		{ID: "anthropic-1", Kind: secrets.KindAnthropic, Ciphertext: sealed(secrets.KindAnthropic, map[string]string{
			"ANTHROPIC_API_KEY": "direct", "ANTHROPIC_MODEL": "claude-opus-5-5", "ANTHROPIC_MODELS": "claude-sonnet-5-5"})},
		{ID: "foundry-a", Kind: secrets.KindAzureFoundry, Name: "calciumate", Ciphertext: sealed(secrets.KindAzureFoundry, map[string]string{
			"FOUNDRY_RESOURCE": "res-a", "FOUNDRY_API_KEY": "ka", "FOUNDRY_CLAUDE": "claude-opus-5-5-fast, claude-opus-5-5"})},
	}
	const (
		toAnthropic = "https://api.anthropic.com/v1/messages"
		toFoundry   = "https://res-a.services.ai.azure.com/anthropic/v1/messages"
	)

	cases := []struct {
		name, pin, model string
		wantStatus       int
		wantSent         string // "" = nothing reaches a provider
		wantBody         string
	}{
		{name: "no pin: the first key that saved the model", model: "claude-opus-5-5", wantStatus: http.StatusOK, wantSent: toAnthropic},
		{name: "pinned to Foundry: Foundry, though Anthropic saved it too", pin: "foundry-a", model: "claude-opus-5-5", wantStatus: http.StatusOK, wantSent: toFoundry},
		{name: "pinned to Anthropic", pin: "anthropic-1", model: "claude-opus-5-5", wantStatus: http.StatusOK, wantSent: toAnthropic},
		{name: "pinned key removed: refused, no other key tried", pin: "deleted-key", model: "claude-opus-5-5",
			wantStatus: http.StatusForbidden, wantBody: "the key chosen for this sandbox was removed"},
		{name: "a model the pinned key didn't save: refused, naming only its models", pin: "foundry-a", model: "claude-sonnet-5-5",
			wantStatus: http.StatusBadRequest, wantBody: `not saved with the key chosen for this sandbox; use one of: claude-opus-5-5-fast, claude-opus-5-5"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := fakeStore{
				sandbox: platform.ModelSandboxRef{ID: sandboxID, State: "active", UserID: ownerID, ModelKeyID: c.pin},
				found:   true,
				rows:    rows,
			}
			relay := New(store, key, workerToken)
			var sent []string
			relay.transport = azureTransport{to: to, base: upstream.Client().Transport, sent: &sent}
			w := httptest.NewRecorder()
			relay.ServeHTTP(w, relayRequest(workerToken, "anthropic/v1/messages", c.model).WithContext(context.Background()))
			if w.Code != c.wantStatus {
				t.Fatalf("status %d, want %d: %q", w.Code, c.wantStatus, w.Body.String())
			}
			switch {
			case c.wantSent == "" && len(sent) != 0:
				t.Fatalf("a provider was called: %v", sent)
			case c.wantSent != "" && (len(sent) != 1 || sent[0] != c.wantSent):
				t.Fatalf("sent %v, want %s", sent, c.wantSent)
			}
			if c.wantBody != "" && !strings.Contains(w.Body.String(), c.wantBody) {
				t.Fatalf("body %q, want it to contain %q", w.Body.String(), c.wantBody)
			}
		})
	}
}
