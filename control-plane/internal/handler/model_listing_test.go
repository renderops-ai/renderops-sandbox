package handler

import (
	"reflect"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/modelrelay"
)

// The listing has one entry per key serving a provider's API, in routing
// order, and each model once, under the key that answers for it.
func TestListedKeysPutEachModelUnderTheKeyThatServesIt(t *testing.T) {
	candidates := []modelrelay.Credentials{
		{Source: modelrelay.SourceAnthropicAPI, Model: "claude-opus-5-5", Models: []string{"claude-opus-5-5"}},
		{Source: modelrelay.SourceAzureFoundry, Name: "calciumate", Model: "claude-opus-5-5", Models: []string{"claude-opus-5-5", "claude-sonnet-5-5"}},
		{Source: modelrelay.SourceAzureFoundry, Model: "claude-opus-5-5", Models: []string{"claude-opus-5-5"}},
	}
	got := listedKeys("anthropic", candidates)
	want := []ModelAccessProvider{
		{Provider: "anthropic", Source: "anthropic_api", DefaultModel: "claude-opus-5-5", Models: []string{"claude-opus-5-5"}},
		// Opus goes to the Anthropic key, so Foundry's default here is Sonnet.
		{Provider: "anthropic", Source: "azure_foundry", Name: "calciumate", DefaultModel: "claude-sonnet-5-5", Models: []string{"claude-sonnet-5-5"}},
		// A key whose every model an earlier key serves isn't listed.
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("listed = %+v", got)
	}
	if got := listedKeys("openai", nil); got != nil {
		t.Fatalf("no keys listed %+v", got)
	}
}
