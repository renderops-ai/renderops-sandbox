// Package modelaccess grants a sandbox's agent access to its owner's model
// through the worker's model proxy (internal/modelproxy) and the control
// plane's relay (internal/modelrelay). The sandbox only ever sees a proxy
// token, never a provider key.
//
// Grant is shared by the public POST /v1/sandboxes/{id}/model-access handler,
// which mints a fresh token per call, and the agent-session runner, which
// grants the same token again after a resume (pausing a sandbox revokes its
// grants) and before the TTL runs out. GrantModel picks one of the models
// saved with the keys, and may name the key; Grant uses the default.
package modelaccess

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/modelrelay"
	"github.com/renderops-ai/renderops-sandbox/shared/modelapi"
	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// TTL bounds one grant; long-running callers grant again before it ends.
const TTL = 4 * time.Hour

var (
	ErrUnavailable        = errors.New("model access is not configured on this server")
	ErrInvalidProvider    = errors.New("provider must be anthropic, openai or deepseek")
	ErrInvalidToken       = errors.New("proxy token must be at least 32 characters without whitespace")
	ErrSandboxNotFound    = errors.New("sandbox not found")
	ErrSandboxNotActive   = errors.New("sandbox must be active to grant model access")
	ErrCredentialsMissing = errors.New("no usable credentials for the provider are saved on the Secrets page")
	ErrNotPlaced          = errors.New("sandbox is not placed on a worker")
	ErrPlacement          = errors.New("sandbox worker placement is unavailable")
	ErrWorker             = errors.New("worker failed to open the model proxy")
	ErrModelNotAllowed    = errors.New("the model is not saved with the keys on the Secrets page")
	ErrKeyNotFound        = errors.New("the key is not one of the saved keys serving the provider")
)

// ModelNotAllowedError is a grant asking for a model that none of the keys
// serving the provider's API saved. It is ErrModelNotAllowed (errors.Is).
type ModelNotAllowedError struct {
	Model string
	// Saved are the models those keys allow, the default first.
	Saved []string
}

func (e *ModelNotAllowedError) Error() string {
	return fmt.Sprintf("model %q is not saved with any key (saved: %s)", e.Model, strings.Join(e.Saved, ", "))
}

// Is makes errors.Is(err, ErrModelNotAllowed) true.
func (e *ModelNotAllowedError) Is(target error) bool { return target == ErrModelNotAllowed }

// Sandboxes reads sandbox ownership and state.
type Sandboxes interface {
	GetSession(ctx context.Context, id string) (*plane.SessionInfo, bool)
}

// Placements resolves the worker that runs a sandbox.
type Placements interface {
	Placement(ctx context.Context, sandboxID string) (orchestrator.Placement, error)
}

// KeyStore reads the user's saved keys and records which one a sandbox's
// grant is pinned to (the relay reads it on every call).
type KeyStore interface {
	modelrelay.SecretStore
	// SetSandboxModelKey pins sandboxID's grant to the saved key keyID; ""
	// unpins it (each call goes to the first key that saved its model).
	SetSandboxModelKey(ctx context.Context, sandboxID, keyID string) error
}

// Workers opens a sandbox's model proxy on its worker.
type Workers interface {
	GrantModelAccess(ctx context.Context, endpoint, sandboxID string, req plane.ModelAccessRequest) (plane.ModelAccessResponse, error)
}

// Granter checks ownership and saved credentials, then has the sandbox's
// worker open its model proxy for one proxy token.
type Granter struct {
	Sandboxes  Sandboxes
	Placements Placements
	Workers    Workers
	Store      KeyStore
	// SecretsKey decrypts saved provider credentials. Empty disables Grant.
	SecretsKey []byte
	// Now defaults to time.Now.
	Now func() time.Time
}

// Grant is what the sandbox's agent needs to reach its model.
type Grant struct {
	Provider  string
	Model     string
	BaseURL   string
	Token     string
	ExpiresAt time.Time
	// Env points the sandbox's agents at the proxy (see AgentEnv).
	Env map[string]string
	// KeyID, KeyName and KeySource are the saved key that answers for the
	// model: the one the grant named, else the first that saved the model.
	// KeyName is "" when unnamed; KeySource is its kind of key.
	KeyID     string
	KeyName   string
	KeySource string
}

// Grant opens model access for sandboxID, which userID must own and which
// must be active, using token as the proxy token, for the key's default
// model. Granting the same token again replaces the previous grant (and
// extends its expiry).
func (g *Granter) Grant(ctx context.Context, userID, sandboxID, provider, token string) (Grant, error) {
	return g.GrantModel(ctx, userID, sandboxID, provider, "", "", token)
}

// GrantModel is Grant for model, one of the models saved with the keys (""
// is the default), on the saved key keyID when set (a secrets.id; "" lets the
// first key that saved the model answer). A key or model that isn't saved is
// refused before anything changes, so the sandbox's current grant stays. The
// grant's key is recorded on the sandbox before the worker opens it, so the
// relay never serves the new grant on the old choice.
func (g *Granter) GrantModel(ctx context.Context, userID, sandboxID, provider, model, keyID, token string) (Grant, error) {
	if len(g.SecretsKey) == 0 {
		return Grant{}, ErrUnavailable
	}
	if !modelapi.Known(provider) {
		return Grant{}, ErrInvalidProvider
	}
	if len(token) < 32 || strings.ContainsAny(token, " \t\r\n") {
		return Grant{}, ErrInvalidToken
	}
	sandbox, found := g.Sandboxes.GetSession(ctx, sandboxID)
	if !found || sandbox.UserID != userID {
		return Grant{}, ErrSandboxNotFound
	}
	if sandbox.State != plane.StateActive {
		return Grant{}, ErrSandboxNotActive
	}
	// The keys that serve the provider's API, in routing order: the
	// provider's own, then Azure AI Foundry. The first one's default is the
	// provider's default; a named model needs a key that saved it.
	candidates, err := modelrelay.Candidates(ctx, g.Store, g.SecretsKey, userID, provider)
	if err != nil {
		slog.Error("saved provider credentials unavailable", "component", "modelaccess", "user_id", userID,
			"provider", provider, "err", err)
		return Grant{}, ErrCredentialsMissing
	}
	if len(candidates) == 0 {
		return Grant{}, ErrCredentialsMissing
	}
	// A named key is the only one that may answer; its default is the
	// grant's default.
	pool := candidates
	if keyID != "" {
		key, ok := modelrelay.KeyByID(candidates, keyID)
		if !ok {
			return Grant{}, ErrKeyNotFound
		}
		pool = []modelrelay.Credentials{key}
	}
	answers, granted := pool[0], pool[0].Model
	if model != "" {
		serving, ok := modelrelay.Serving(pool, model)
		if !ok {
			return Grant{}, &ModelNotAllowedError{Model: model, Saved: modelrelay.SavedModels(pool)}
		}
		answers, granted = serving, model
	}
	placement, err := g.Placements.Placement(ctx, sandboxID)
	if err != nil {
		if errors.Is(err, orchestrator.ErrSandboxNotFound) {
			return Grant{}, fmt.Errorf("%w: %w", ErrNotPlaced, err)
		}
		return Grant{}, fmt.Errorf("%w: %w", ErrPlacement, err)
	}

	now := time.Now
	if g.Now != nil {
		now = g.Now
	}
	expiresAt := now().Add(TTL).UTC().Truncate(time.Second)
	if err := g.Store.SetSandboxModelKey(ctx, sandboxID, keyID); err != nil {
		slog.Error("model access key pin failed", "component", "modelaccess", "sandbox_id", sandboxID,
			"key_id", keyID, "err", err)
		return Grant{}, fmt.Errorf("record the grant's key: %w", err)
	}
	workerCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	opened, err := g.Workers.GrantModelAccess(workerCtx, placement.Endpoint, sandboxID, plane.ModelAccessRequest{
		Provider: provider, Model: granted, Token: token, ExpiresAt: expiresAt,
	})
	if err != nil {
		slog.Error("worker model access grant failed", "component", "modelaccess", "sandbox_id", sandboxID,
			"worker_id", placement.WorkerID, "err", err)
		return Grant{}, fmt.Errorf("%w: %w", ErrWorker, err)
	}
	return Grant{
		Provider:  provider,
		Model:     granted,
		BaseURL:   opened.BaseURL,
		Token:     token,
		ExpiresAt: expiresAt,
		Env:       AgentEnv(provider, opened.BaseURL, token, granted),
		KeyID:     answers.ID,
		KeyName:   answers.Name,
		KeySource: answers.Source,
	}, nil
}

// AgentEnv is what a sandbox's agents need to reach provider's model through
// the proxy at baseURL, the proxy's root. Every grant sets the SPAWN_MODEL_*
// variables (one contract for every harness), and each API the provider
// speaks gets the variables its clients read:
//   - Anthropic's Messages API (anthropic; deepseek under /anthropic): Claude
//     Code's, from ClaudeCodeEnv.
//   - OpenAI's Responses and Chat Completions APIs (openai under /v1; deepseek
//     at the root): SPAWN_OPENAI_BASE_URL for configs that name a provider
//     (Codex, OpenCode), and OPENAI_BASE_URL / OPENAI_API_KEY for an OpenAI
//     grant, which OpenAI's SDKs read by default.
//
// The token is a proxy token, useless outside this sandbox; no provider key
// is ever in the environment.
func AgentEnv(provider, baseURL, token, model string) map[string]string {
	env := map[string]string{}
	switch provider {
	case modelapi.Anthropic:
		env = ClaudeCodeEnv(baseURL, token, model)
	case modelapi.OpenAI:
		env["SPAWN_OPENAI_BASE_URL"] = baseURL + "/v1"
		env["OPENAI_BASE_URL"] = baseURL + "/v1"
		env["OPENAI_API_KEY"] = token
	case modelapi.DeepSeek:
		env = ClaudeCodeEnv(baseURL+"/anthropic", token, model)
		env["SPAWN_OPENAI_BASE_URL"] = baseURL
	}
	env["SPAWN_MODEL_PROVIDER"] = provider
	env["SPAWN_MODEL"] = model
	env["SPAWN_MODEL_TOKEN"] = token
	env["SPAWN_MODEL_BASE_URL"] = baseURL
	return env
}

// ClaudeCodeEnv points Claude Code at the sandbox's model proxy and pins every
// model alias to the granted model, so background calls (which default to a
// smaller model) are not refused by the relay.
func ClaudeCodeEnv(baseURL, token, model string) map[string]string {
	return map[string]string{
		"ANTHROPIC_BASE_URL":                       baseURL,
		"ANTHROPIC_AUTH_TOKEN":                     token,
		"ANTHROPIC_MODEL":                          model,
		"ANTHROPIC_DEFAULT_OPUS_MODEL":             model,
		"ANTHROPIC_DEFAULT_SONNET_MODEL":           model,
		"ANTHROPIC_DEFAULT_HAIKU_MODEL":            model,
		"ANTHROPIC_SMALL_FAST_MODEL":               model,
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
	}
}

// NewToken returns a random proxy token.
func NewToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("read random proxy token: %w", err)
	}
	return hex.EncodeToString(raw), nil
}
