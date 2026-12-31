package modelrelay

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/secrets"
	"github.com/renderops-ai/renderops-sandbox/db/platform"
	"github.com/renderops-ai/renderops-sandbox/shared/modelapi"
)

func foundryValues() map[string]string {
	return map[string]string{
		"FOUNDRY_RESOURCE":  "my-res",
		"FOUNDRY_API_KEY":   "foundry-key",
		"FOUNDRY_CLAUDE":    "claude-opus-5-5-fast, claude-sonnet-5-5",
		"FOUNDRY_RESPONSES": "gpt-5-2,DeepSeek-R1",
	}
}

func TestFoundryCredentials(t *testing.T) {
	claude, err := FoundryCredentials(foundryValues(), modelapi.Anthropic)
	if err != nil {
		t.Fatal(err)
	}
	if claude.BaseURL != "https://my-res.services.ai.azure.com/anthropic" || claude.Kind != secrets.KindAzureFoundry ||
		claude.Source != SourceAzureFoundry || claude.Model != "claude-opus-5-5-fast" ||
		!slices.Equal(claude.Models, []string{"claude-opus-5-5-fast", "claude-sonnet-5-5"}) {
		t.Fatalf("claude = %+v", claude)
	}
	gpt, err := FoundryCredentials(foundryValues(), modelapi.OpenAI)
	if err != nil {
		t.Fatal(err)
	}
	if gpt.BaseURL != "https://my-res.openai.azure.com/openai/v1" || gpt.Model != "gpt-5-2" ||
		!slices.Equal(gpt.Models, []string{"gpt-5-2", "DeepSeek-R1"}) {
		t.Fatalf("openai = %+v", gpt)
	}

	// A key moved from the Anthropic slot keeps the Claude URL that worked.
	moved := foundryValues()
	moved["FOUNDRY_ANTHROPIC_URL"] = "https://my-res.openai.azure.com/anthropic/"
	if c, err := FoundryCredentials(moved, modelapi.Anthropic); err != nil || c.BaseURL != "https://my-res.openai.azure.com/anthropic" {
		t.Fatalf("override = %+v, %v", c, err)
	}
	// ...but a Foundry key goes only to Azure AI Foundry hosts.
	for _, bad := range []string{"https://example.com/anthropic", "http://my-res.services.ai.azure.com/anthropic", "https://services.ai.azure.com/anthropic"} {
		v := foundryValues()
		v["FOUNDRY_ANTHROPIC_URL"] = bad
		if _, err := FoundryCredentials(v, modelapi.Anthropic); err == nil {
			t.Errorf("override %q accepted", bad)
		}
	}
	bad := foundryValues()
	bad["FOUNDRY_RESOURCE"] = "evil.example.com/x"
	if _, err := FoundryCredentials(bad, modelapi.OpenAI); err == nil || errors.Is(err, ErrNoCredentials) {
		t.Errorf("bad resource: %v", err)
	}
	// No key, none of the family's deployments, or a family Foundry doesn't serve.
	noKey := foundryValues()
	delete(noKey, "FOUNDRY_API_KEY")
	noGPT := foundryValues()
	delete(noGPT, "FOUNDRY_RESPONSES")
	for name, c := range map[string]struct {
		values map[string]string
		family string
	}{"no key": {noKey, modelapi.Anthropic}, "no gpt": {noGPT, modelapi.OpenAI}, "deepseek": {foundryValues(), modelapi.DeepSeek}} {
		if _, err := FoundryCredentials(c.values, c.family); !errors.Is(err, ErrNoCredentials) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// candidateStore saves values for each kind (sealed like the platform does).
func candidateStore(t *testing.T, key []byte, byKind map[string]map[string]string) fakeStore {
	t.Helper()
	store := fakeStore{sandbox: platform.ModelSandboxRef{ID: sandboxID, State: "active", UserID: ownerID}, found: true, byKind: map[string]string{}}
	for kind, values := range byKind {
		store.byKind[kind] = seal(t, key, ownerID, kind, values)
	}
	return store
}

func TestCandidatesRouteEachFamilyToItsKeys(t *testing.T) {
	key := make([]byte, 32)
	ctx := context.Background()
	store := candidateStore(t, key, map[string]map[string]string{
		secrets.KindAnthropic:    {"ANTHROPIC_API_KEY": "direct", "ANTHROPIC_MODEL": "claude-opus-5-5"},
		secrets.KindAzureFoundry: {"FOUNDRY_RESOURCE": "my-res", "FOUNDRY_API_KEY": "fk", "FOUNDRY_CLAUDE": "claude-opus-5-5,claude-sonnet-5-5", "FOUNDRY_RESPONSES": "gpt-5-2"},
	})

	claude, err := Candidates(ctx, store, key, ownerID, modelapi.Anthropic)
	if err != nil || len(claude) != 2 || claude[0].Kind != secrets.KindAnthropic || claude[1].Kind != secrets.KindAzureFoundry {
		t.Fatalf("anthropic candidates = %+v, %v", claude, err)
	}
	// A name both saved goes to the provider's own key; a Foundry-only one to Foundry.
	if c, ok := Serving(claude, "claude-opus-5-5"); !ok || c.Kind != secrets.KindAnthropic {
		t.Errorf("clash served by %+v", c)
	}
	if c, ok := Serving(claude, "claude-sonnet-5-5"); !ok || c.Kind != secrets.KindAzureFoundry {
		t.Errorf("foundry-only served by %+v", c)
	}
	if _, ok := Serving(claude, "gpt-5-2"); ok {
		t.Error("a GPT deployment served Anthropic's API")
	}
	if got := SavedModels(claude); !slices.Equal(got, []string{"claude-opus-5-5", "claude-sonnet-5-5"}) {
		t.Errorf("saved = %v", got)
	}

	gpt, err := Candidates(ctx, store, key, ownerID, modelapi.OpenAI)
	if err != nil || len(gpt) != 1 || gpt[0].Model != "gpt-5-2" {
		t.Fatalf("openai candidates = %+v, %v", gpt, err)
	}
	if none, err := Candidates(ctx, store, key, ownerID, modelapi.DeepSeek); err != nil || len(none) != 0 {
		t.Errorf("deepseek = %+v, %v", none, err)
	}
	if _, err := Candidates(ctx, store, key, ownerID, "mistral"); err == nil {
		t.Error("unknown family accepted")
	}
}

func TestCandidatesSkipABrokenKeyAndFailOnTheStore(t *testing.T) {
	key := make([]byte, 32)
	ctx := context.Background()
	store := candidateStore(t, key, map[string]map[string]string{
		secrets.KindAnthropic: {"ANTHROPIC_API_KEY": "direct"},
	})
	// Sealed for another kind: it doesn't decrypt as a Foundry secret.
	store.byKind[secrets.KindAzureFoundry] = seal(t, key, ownerID, secrets.KindAnthropic, foundryValues())
	got, err := Candidates(ctx, store, key, ownerID, modelapi.Anthropic)
	if err != nil || len(got) != 1 || got[0].Kind != secrets.KindAnthropic {
		t.Fatalf("candidates = %+v, %v", got, err)
	}
	store.err = errors.New("db down")
	if _, err := Candidates(ctx, store, key, ownerID, modelapi.Anthropic); !errors.Is(err, ErrSecretStore) {
		t.Fatalf("store failure: %v", err)
	}
}

// A Foundry secret encrypted by the dashboard's own code
// (renderops-platform src/lib/server/secrets-crypto.js encryptValues), so the
// two agree on the new kind. The key is the test key below, not a real one.
const dashboardFoundryFixture = "v1:F99N5dNb9yZcQEJ/bIJwJnnZ2b1lVlM1RpJLFf5r/hPCrR8QD1EFVQMh5l4tQ9IlWtV6iptmbmfEj7XTQE4GDSRl0uhf38LL7aBUXszLQL908dY1MXlch5+2PzlOO07mU2nEIRwcY1FdKLDF9iH3Yrp3cdJ/ZqTdyiZ3a+I+gbcoMHOtS+yXl9yhw6X9EgZD4CmwKsLN1ZAS16ihHNkC"

func TestDashboardFoundryFixtureDecrypts(t *testing.T) {
	key, err := base64.StdEncoding.DecodeString("BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc=")
	if err != nil {
		t.Fatal(err)
	}
	store := fakeStore{byKind: map[string]string{secrets.KindAzureFoundry: dashboardFoundryFixture}}
	got, err := Candidates(context.Background(), store, key, ownerID, modelapi.OpenAI)
	if err != nil || len(got) != 1 || got[0].BaseURL != "https://fixture-res.openai.azure.com/openai/v1" || got[0].Model != "gpt-5-2" {
		t.Fatalf("fixture = %+v, %v", got, err)
	}
}

// azureTransport sends every request to the fake provider and records the
// URL it was meant for.
type azureTransport struct {
	to   *url.URL
	base http.RoundTripper
	sent *[]string
}

func (a azureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	*a.sent = append(*a.sent, r.URL.String())
	out := r.Clone(r.Context())
	out.URL.Scheme, out.URL.Host, out.Host = a.to.Scheme, a.to.Host, a.to.Host
	return a.base.RoundTrip(out)
}

func TestRelayForwardsEachFamilyToFoundry(t *testing.T) {
	var seen *http.Request
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Clone(context.Background())
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "{}")
	}))
	t.Cleanup(upstream.Close)
	to, _ := url.Parse(upstream.URL)
	key := make([]byte, 32)
	store := candidateStore(t, key, map[string]map[string]string{secrets.KindAzureFoundry: foundryValues()})
	relay := New(store, key, workerToken)
	var sent []string
	relay.transport = azureTransport{to: to, base: upstream.Client().Transport, sent: &sent}

	cases := []struct {
		path, model, want, header string
	}{
		{"anthropic/v1/messages", "claude-sonnet-5-5", "https://my-res.services.ai.azure.com/anthropic/v1/messages", "X-Api-Key"},
		{"openai/v1/responses", "DeepSeek-R1", "https://my-res.openai.azure.com/openai/v1/responses", "Api-Key"},
	}
	for _, c := range cases {
		seen, sent = nil, nil
		w := httptest.NewRecorder()
		relay.ServeHTTP(w, relayRequest(workerToken, c.path, c.model))
		if w.Code != http.StatusOK || len(sent) != 1 || sent[0] != c.want {
			t.Fatalf("%s: status %d sent %v body %q", c.path, w.Code, sent, w.Body.String())
		}
		if got := seen.Header.Get(c.header); got != "foundry-key" {
			t.Errorf("%s: %s = %q", c.path, c.header, got)
		}
		if seen.Header.Get("Authorization") != "" || (c.header == "Api-Key" && seen.Header.Get("X-Api-Key") != "") {
			t.Errorf("%s: another auth header reached Azure: %v", c.path, seen.Header)
		}
	}

	// A model the family's keys didn't save is refused, naming those that are.
	w := httptest.NewRecorder()
	relay.ServeHTTP(w, relayRequest(workerToken, "openai/v1/responses", "claude-sonnet-5-5"))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "gpt-5-2, DeepSeek-R1") {
		t.Fatalf("refusal: %d %q", w.Code, w.Body.String())
	}
}

// A user can save several keys of a kind: two Azure AI Foundry resources and
// an Anthropic key all serve Claude, in routing order (the provider's own key
// first, then the resources oldest first), and each model goes to the one that
// saved it, or the first that did.
func TestCandidatesWithSeveralConnections(t *testing.T) {
	key := make([]byte, 32)
	ctx := context.Background()
	sealed := func(kind string, values map[string]string) string { return seal(t, key, ownerID, kind, values) }
	store := fakeStore{rows: []platform.StoredSecret{
		{ID: "foundry-a", Kind: secrets.KindAzureFoundry, Name: "calciumate", Ciphertext: sealed(secrets.KindAzureFoundry, map[string]string{
			"FOUNDRY_RESOURCE": "res-a", "FOUNDRY_API_KEY": "ka", "FOUNDRY_CLAUDE": "claude-opus-5-5-fast, claude-dup", "FOUNDRY_RESPONSES": "gpt-4o"})},
		{ID: "anthropic-1", Kind: secrets.KindAnthropic, Ciphertext: sealed(secrets.KindAnthropic, map[string]string{
			"ANTHROPIC_API_KEY": "direct", "ANTHROPIC_MODEL": "claude-opus-5-5"})},
		{ID: "foundry-b", Kind: secrets.KindAzureFoundry, Name: "eu", Ciphertext: sealed(secrets.KindAzureFoundry, map[string]string{
			"FOUNDRY_RESOURCE": "res-b", "FOUNDRY_API_KEY": "kb", "FOUNDRY_CLAUDE": "claude-sonnet-5-5, claude-dup", "FOUNDRY_RESPONSES": "DeepSeek-R1"})},
	}}

	claude, err := Candidates(ctx, store, key, ownerID, modelapi.Anthropic)
	if err != nil || len(claude) != 3 {
		t.Fatalf("candidates = %+v, %v", claude, err)
	}
	var order []string
	for _, c := range claude {
		order = append(order, c.ID+"/"+c.Name)
	}
	if !slices.Equal(order, []string{"anthropic-1/", "foundry-a/calciumate", "foundry-b/eu"}) {
		t.Fatalf("order = %q", order)
	}
	for model, want := range map[string]string{
		"claude-opus-5-5":      "anthropic-1",
		"claude-opus-5-5-fast": "foundry-a",
		"claude-sonnet-5-5":    "foundry-b",
		"claude-dup":           "foundry-a", // saved twice: the first answers
	} {
		if c, ok := Serving(claude, model); !ok || c.ID != want {
			t.Errorf("%s served by %q", model, c.ID)
		}
	}
	if c, _ := Serving(claude, "claude-sonnet-5-5"); c.BaseURL != "https://res-b.services.ai.azure.com/anthropic" || c.APIKey != "kb" {
		t.Errorf("second resource's credentials = %+v", c)
	}

	gpt, err := Candidates(ctx, store, key, ownerID, modelapi.OpenAI)
	if err != nil || len(gpt) != 2 {
		t.Fatalf("openai candidates = %+v, %v", gpt, err)
	}
	if c, ok := Serving(gpt, "DeepSeek-R1"); !ok || c.BaseURL != "https://res-b.openai.azure.com/openai/v1" || c.Name != "eu" {
		t.Errorf("DeepSeek-R1 served by %+v", c)
	}
}
