package handler

import (
	"reflect"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/modelrelay"
)

// The listing has one entry per key serving a provider's API, in routing
// order, each with its id and every model it saved, its default first: the
// same model under two keys is two choices (a grant's key_id picks one).
func TestListedKeysListEveryKeyWithAllItsModels(t *testing.T) {
	candidates := []modelrelay.Credentials{
		{ID: "k-anthropic", Source: modelrelay.SourceAnthropicAPI, Model: "claude-opus-5-5", Models: []string{"claude-opus-5-5"}},
		{ID: "k-calciumate", Source: modelrelay.SourceAzureFoundry, Name: "calciumate", Model: "claude-opus-5-5", Models: []string{"claude-opus-5-5", "claude-sonnet-5-5"}},
		{ID: "k-other", Source: modelrelay.SourceAzureFoundry, Model: "claude-opus-5-5", Models: []string{"claude-opus-5-5"}},
		// A key with no models (none can be saved that way) isn't listed.
		{ID: "k-empty", Source: modelrelay.SourceAzureFoundry},
	}
	got := listedKeys("anthropic", candidates)
	want := []ModelAccessProvider{
		{Provider: "anthropic", Source: "anthropic_api", ID: "k-anthropic", DefaultModel: "claude-opus-5-5", Models: []string{"claude-opus-5-5"}},
		{Provider: "anthropic", Source: "azure_foundry", ID: "k-calciumate", Name: "calciumate", DefaultModel: "claude-opus-5-5", Models: []string{"claude-opus-5-5", "claude-sonnet-5-5"}},
		{Provider: "anthropic", Source: "azure_foundry", ID: "k-other", DefaultModel: "claude-opus-5-5", Models: []string{"claude-opus-5-5"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("listed = %+v", got)
	}
	// The listing owns its slices: editing it can't change the credentials.
	got[0].Models[0] = "edited"
	if candidates[0].Models[0] != "claude-opus-5-5" {
		t.Fatal("listedKeys shares the credentials' model slice")
	}
	if got := listedKeys("openai", nil); got != nil {
		t.Fatalf("no keys listed %+v", got)
	}
}

func TestValidKeyID(t *testing.T) {
	for id, want := range map[string]bool{
		"0b0f017f-c53c-4be6-acc5-b3edaf3008b7": true,
		"0B0F017F-C53C-4BE6-ACC5-B3EDAF3008B7": false, // only the listed (lowercase) form
		"0b0f017fc53c4be6acc5b3edaf3008b7":     false,
		"":                                     false,
		"calciumate":                           false,
	} {
		if got := validKeyID(id); got != want {
			t.Errorf("validKeyID(%q) = %v, want %v", id, got, want)
		}
	}
}
