package modelaccess

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// pinStore is kindStore (one saved key per kind, id "s-<kind>") that also
// records every pin a grant writes.
type pinStore struct {
	kindStore
	pins *[]string
}

func (p pinStore) SetSandboxModelKey(_ context.Context, id, keyID string) error {
	*p.pins = append(*p.pins, id+"="+keyID)
	return nil
}

// failingPins can't record a pin.
type failingPins struct{ kindStore }

func (failingPins) SetSandboxModelKey(context.Context, string, string) error {
	return errors.New("database is down")
}

// twoClaudeKeys saves claude-opus-5-5 on both an Anthropic key and an Azure
// AI Foundry resource: the Anthropic key comes first in routing order.
func twoClaudeKeys(t *testing.T, g *Granter) kindStore {
	t.Helper()
	return kindStore{
		"anthropic": seal(t, g.SecretsKey, ownerID, "anthropic", map[string]string{
			"ANTHROPIC_API_KEY": "sk-test", "ANTHROPIC_MODEL": "claude-opus-5-5", "ANTHROPIC_MODELS": "claude-sonnet-5-5",
		}),
		"azure_foundry": seal(t, g.SecretsKey, ownerID, "azure_foundry", map[string]string{
			"FOUNDRY_RESOURCE": "calciumate", "FOUNDRY_API_KEY": "fk",
			"FOUNDRY_CLAUDE": "claude-opus-5-5-fast,claude-opus-5-5",
		}),
	}
}

// A grant that names a key uses that key only, even for a model an earlier
// key also saved, and records the key on the sandbox before the worker opens
// the grant; one that names none unpins and goes to the first key.
func TestGrantModelOnANamedKey(t *testing.T) {
	g, workers := newGranter(t, plane.StateActive)
	var pins []string
	g.Store = pinStore{kindStore: twoClaudeKeys(t, g), pins: &pins}
	ctx := context.Background()

	grant, err := g.GrantModel(ctx, ownerID, sandboxID, "anthropic", "claude-opus-5-5", "s-azure_foundry", testToken)
	if err != nil {
		t.Fatalf("GrantModel on the Foundry key: %v", err)
	}
	if grant.Model != "claude-opus-5-5" || grant.KeyID != "s-azure_foundry" || grant.KeySource != "azure_foundry" {
		t.Fatalf("grant = %+v", grant)
	}
	if len(workers.requests) != 1 || workers.requests[0].Model != "claude-opus-5-5" {
		t.Fatalf("worker requests %+v", workers.requests)
	}

	// No model: the named key's default, not the first key's.
	grant, err = g.GrantModel(ctx, ownerID, sandboxID, "anthropic", "", "s-azure_foundry", testToken)
	if err != nil || grant.Model != "claude-opus-5-5-fast" || grant.KeyID != "s-azure_foundry" {
		t.Fatalf("named key's default = %+v, %v", grant, err)
	}

	// No key: the first key that saved the model answers, and the pin is cleared.
	grant, err = g.GrantModel(ctx, ownerID, sandboxID, "anthropic", "claude-opus-5-5", "", testToken)
	if err != nil || grant.KeyID != "s-anthropic" || grant.KeySource != "anthropic_api" {
		t.Fatalf("unnamed grant = %+v, %v", grant, err)
	}
	if want := []string{sandboxID + "=s-azure_foundry", sandboxID + "=s-azure_foundry", sandboxID + "="}; !reflect.DeepEqual(pins, want) {
		t.Fatalf("pins = %q, want %q", pins, want)
	}
}

// A key that isn't saved, or a model the named key didn't save, is refused
// before anything changes: no pin, no worker call (the current grant stays).
func TestGrantModelRefusesAnUnknownKeyOrAModelNotOnIt(t *testing.T) {
	g, workers := newGranter(t, plane.StateActive)
	var pins []string
	g.Store = pinStore{kindStore: twoClaudeKeys(t, g), pins: &pins}
	ctx := context.Background()

	if _, err := g.GrantModel(ctx, ownerID, sandboxID, "anthropic", "claude-opus-5-5", "s-deleted", testToken); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("unknown key err = %v, want ErrKeyNotFound", err)
	}
	// claude-sonnet-5-5 is on the Anthropic key, not on the Foundry one.
	_, err := g.GrantModel(ctx, ownerID, sandboxID, "anthropic", "claude-sonnet-5-5", "s-azure_foundry", testToken)
	var notSaved *ModelNotAllowedError
	if !errors.As(err, &notSaved) || !errors.Is(err, ErrModelNotAllowed) {
		t.Fatalf("model not on the key err = %v", err)
	}
	if want := []string{"claude-opus-5-5-fast", "claude-opus-5-5"}; !reflect.DeepEqual(notSaved.Saved, want) {
		t.Fatalf("saved = %q, want only the named key's %q", notSaved.Saved, want)
	}
	if len(pins) != 0 || len(workers.requests) != 0 {
		t.Fatalf("refusals changed something: pins %q, worker requests %+v", pins, workers.requests)
	}
}

// A pin that can't be recorded fails the grant before the worker opens it, so
// the relay can't serve a new grant on the old choice.
func TestGrantModelFailsWhenThePinCantBeRecorded(t *testing.T) {
	g, workers := newGranter(t, plane.StateActive)
	g.Store = failingPins{twoClaudeKeys(t, g)}
	if _, err := g.GrantModel(context.Background(), ownerID, sandboxID, "anthropic", "", "s-azure_foundry", testToken); err == nil {
		t.Fatal("grant succeeded without recording its key")
	}
	if len(workers.requests) != 0 {
		t.Fatalf("worker asked anyway: %+v", workers.requests)
	}
}
