package modelaccess

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/db/platform"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// kindStore holds the owner's saved secrets, one per kind.
type kindStore map[string]string

func (kindStore) GetSandbox(context.Context, string) (platform.SandboxRef, bool, error) {
	return platform.SandboxRef{}, false, nil
}

func (k kindStore) ProviderSecrets(_ context.Context, userID string, kinds []string) ([]platform.StoredSecret, error) {
	var out []platform.StoredSecret
	for _, kind := range kinds {
		if s, ok := k[kind]; ok && userID == ownerID {
			out = append(out, platform.StoredSecret{ID: "s-" + kind, Kind: kind, Ciphertext: s})
		}
	}
	return out, nil
}

// An Azure AI Foundry resource serves two APIs: its Claude deployments
// Anthropic's, its others OpenAI's Responses API.
func TestGrantModelFromAzureFoundry(t *testing.T) {
	g, workers := newGranter(t, plane.StateActive)
	foundry := seal(t, g.SecretsKey, ownerID, "azure_foundry", map[string]string{
		"FOUNDRY_RESOURCE": "my-res", "FOUNDRY_API_KEY": "fk",
		"FOUNDRY_CLAUDE": "claude-opus-5-5-fast", "FOUNDRY_RESPONSES": "gpt-5-2,DeepSeek-R1",
	})
	g.Store = kindStore{"azure_foundry": foundry}
	ctx := context.Background()

	// Claude Code's default is Foundry's first Claude deployment.
	grant, err := g.GrantModel(ctx, ownerID, sandboxID, "anthropic", "", testToken)
	if err != nil || grant.Model != "claude-opus-5-5-fast" || grant.Env["ANTHROPIC_MODEL"] != "claude-opus-5-5-fast" {
		t.Fatalf("claude default = %+v, %v", grant, err)
	}
	// OpenCode on another family's deployment, granted as openai.
	grant, err = g.GrantModel(ctx, ownerID, sandboxID, "openai", "DeepSeek-R1", testToken)
	if err != nil || grant.Model != "DeepSeek-R1" || grant.Env["SPAWN_MODEL_PROVIDER"] != "openai" ||
		workers.requests[1].Provider != "openai" || workers.requests[1].Model != "DeepSeek-R1" {
		t.Fatalf("openai grant = %+v, %v (worker %+v)", grant, err, workers.requests)
	}
	// A Claude deployment isn't granted for OpenAI's API; the refusal lists that API's models.
	_, err = g.GrantModel(ctx, ownerID, sandboxID, "openai", "claude-opus-5-5-fast", testToken)
	var notSaved *ModelNotAllowedError
	if !errors.As(err, &notSaved) || !reflect.DeepEqual(notSaved.Saved, []string{"gpt-5-2", "DeepSeek-R1"}) {
		t.Fatalf("claude as openai: %v", err)
	}

	// With an Anthropic key saved too, it stays the default (as before Foundry
	// had its own kind), and Foundry's other names still grant.
	g.Store = kindStore{"azure_foundry": foundry, "anthropic": seal(t, g.SecretsKey, ownerID, "anthropic", map[string]string{
		"ANTHROPIC_API_KEY": "sk-test", "ANTHROPIC_MODEL": "claude-opus-5-5",
	})}
	if grant, err = g.GrantModel(ctx, ownerID, sandboxID, "anthropic", "", testToken); err != nil || grant.Model != "claude-opus-5-5" {
		t.Fatalf("default with both = %+v, %v", grant, err)
	}
	if grant, err = g.GrantModel(ctx, ownerID, sandboxID, "anthropic", "claude-opus-5-5-fast", testToken); err != nil || grant.Model != "claude-opus-5-5-fast" {
		t.Fatalf("foundry model with both = %+v, %v", grant, err)
	}
	if len(workers.requests) != 4 {
		t.Fatalf("a refused model reached the worker: %+v", workers.requests)
	}
}

// No key serving the API is ErrCredentialsMissing, as before.
func TestGrantModelWithoutAKeyForTheAPI(t *testing.T) {
	g, _ := newGranter(t, plane.StateActive)
	g.Store = kindStore{"azure_foundry": seal(t, g.SecretsKey, ownerID, "azure_foundry", map[string]string{
		"FOUNDRY_RESOURCE": "my-res", "FOUNDRY_API_KEY": "fk", "FOUNDRY_CLAUDE": "claude-opus-5-5",
	})}
	if _, err := g.GrantModel(context.Background(), ownerID, sandboxID, "openai", "", testToken); !errors.Is(err, ErrCredentialsMissing) {
		t.Fatalf("err = %v", err)
	}
}
