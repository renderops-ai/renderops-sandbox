package modelaccess

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// GrantModel grants one of the models saved with the key, pinned everywhere
// the default would be; an unsaved one is refused before the worker is asked,
// so the sandbox's current grant stays.
func TestGrantModelPicksASavedModel(t *testing.T) {
	g, workers := newGranter(t, plane.StateActive)
	g.Store = fakeStore{secret: seal(t, g.SecretsKey, ownerID, "anthropic", map[string]string{
		"ANTHROPIC_API_KEY": "sk-test", "ANTHROPIC_MODEL": "claude-opus-5-5", "ANTHROPIC_MODELS": "claude-sonnet-5-5",
	})}
	ctx := context.Background()

	grant, err := g.GrantModel(ctx, ownerID, sandboxID, "anthropic", "claude-sonnet-5-5", "", testToken)
	if err != nil {
		t.Fatalf("GrantModel: %v", err)
	}
	if grant.Model != "claude-sonnet-5-5" || len(workers.requests) != 1 || workers.requests[0].Model != "claude-sonnet-5-5" {
		t.Fatalf("grant %+v, worker requests %+v", grant, workers.requests)
	}
	for _, name := range []string{"ANTHROPIC_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_SMALL_FAST_MODEL", "SPAWN_MODEL"} {
		if grant.Env[name] != "claude-sonnet-5-5" {
			t.Errorf("%s = %q", name, grant.Env[name])
		}
	}

	// "" is the key's default, as Grant has always given.
	grant, err = g.GrantModel(ctx, ownerID, sandboxID, "anthropic", "", "", testToken)
	if err != nil || grant.Model != "claude-opus-5-5" || workers.requests[1].Model != "claude-opus-5-5" {
		t.Fatalf("default grant = %+v, %v", grant, err)
	}

	_, err = g.GrantModel(ctx, ownerID, sandboxID, "anthropic", "claude-haiku-5-5", "", testToken)
	var notSaved *ModelNotAllowedError
	if !errors.Is(err, ErrModelNotAllowed) || !errors.As(err, &notSaved) ||
		notSaved.Model != "claude-haiku-5-5" || !reflect.DeepEqual(notSaved.Saved, []string{"claude-opus-5-5", "claude-sonnet-5-5"}) {
		t.Fatalf("unsaved model: %v", err)
	}
	if len(workers.requests) != 2 {
		t.Fatalf("an unsaved model reached the worker: %+v", workers.requests)
	}
}
