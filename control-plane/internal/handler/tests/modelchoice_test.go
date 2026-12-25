package handler_test

import (
	"crypto/rand"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/handler"
	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/middleware"
	"github.com/renderops-ai/renderops-sandbox/db/platform"
	"github.com/renderops-ai/renderops-sandbox/shared/orchestrator"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

// Choosing among the models saved with a key: the grant's model field and
// GET /v1/model-access, behind the real auth and logging middleware.

// twoModels is an Anthropic API key with a second saved model.
func twoModels() map[string]string {
	return map[string]string{
		"ANTHROPIC_API_KEY": "sk-ant-test", "ANTHROPIC_MODEL": "claude-opus-5-5", "ANTHROPIC_MODELS": "claude-sonnet-5-5",
	}
}

// newModelChoiceFixture is newModelAccessFixture with values saved and the
// listing route too; secretsKey false runs both without a secrets key.
func newModelChoiceFixture(t *testing.T, values map[string]string, secretsKey bool, answers ...any) *modelAccessFixture {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	store := modelSecretStore{secret: sealSecret(t, key, "tenant-1", "anthropic", values)}
	if !secretsKey {
		key = nil
	}
	sessions := newFakeSessionService()
	sessions.sessions[modelAccessSandboxID] = &plane.SessionInfo{ID: modelAccessSandboxID, UserID: "tenant-1", State: plane.StateActive}
	placements := &fakePlacementResolver{placement: orchestrator.Placement{
		SandboxID: modelAccessSandboxID, WorkerID: "worker-1", Endpoint: "http://10.0.0.4:9876",
	}}
	f := &modelAccessFixture{
		workers: &fakeModelWorker{},
		execer:  &cliExecer{answers: answers},
		resolver: &fakePlatformService{
			record: platform.KeyRecord{ID: "key-1", UserID: "tenant-1", IsActive: true, BalanceUSD: 10},
			runCh:  make(chan platform.SandboxRun, 8), sandboxLogCh: make(chan platform.SandboxLog, 8),
		},
		logs: &lockedBuffer{},
	}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/sandboxes/{sandboxID}/model-access",
		handler.CreateModelAccessHandler(sessions, placements, f.workers, store, key, f.execer))
	mux.HandleFunc("GET /v1/model-access", handler.ListModelAccessHandler(store, key))
	f.server = middleware.Logging(middleware.Auth(f.resolver, testExecutionPolicy(), testBillingConfig())(mux))
	return f
}

func TestModelAccessGrantsAChosenSavedModel(t *testing.T) {
	f := newModelChoiceFixture(t, twoModels(), true, "spawn-env-file-ok\n")
	code, body, decoded := f.post(t, `{"provider":"anthropic","model":"claude-sonnet-5-5","env_file":"/var/lib/spawn/cli/env"}`)
	if code != http.StatusCreated || decoded["model"] != "claude-sonnet-5-5" {
		t.Fatalf("status = %d: %s", code, body)
	}
	if len(f.workers.grants) != 1 || f.workers.grants[0].Model != "claude-sonnet-5-5" {
		t.Fatalf("worker grants = %+v", f.workers.grants)
	}
	content := envFileContent(t, f.execer.commands[0])
	for _, want := range []string{"export ANTHROPIC_MODEL='claude-sonnet-5-5'\n", "export SPAWN_MODEL='claude-sonnet-5-5'\n",
		"export ANTHROPIC_SMALL_FAST_MODEL='claude-sonnet-5-5'\n"} {
		if !strings.Contains(content, want) {
			t.Errorf("env file lacks %q:\n%s", want, content)
		}
	}
	if lines := strings.Count(content, "\n"); lines != 13 {
		t.Errorf("env file has %d lines, want 13:\n%s", lines, content)
	}
}

// A model that isn't saved grants nothing and writes nothing; a malformed one
// is refused before a token is minted; unknown fields stay refused.
func TestModelAccessRefusesAModelNotSaved(t *testing.T) {
	f := newModelChoiceFixture(t, twoModels(), true, "spawn-env-file-ok\n")
	code, body, decoded := f.post(t, `{"provider":"anthropic","model":"claude-haiku-5-5","env_file":"/var/lib/spawn/cli/env"}`)
	if code != http.StatusBadRequest || decoded["code"] != "model_not_allowed" {
		t.Fatalf("status = %d: %s", code, body)
	}
	message, _ := decoded["message"].(string)
	if !strings.Contains(message, "claude-haiku-5-5") || !strings.Contains(message, "saved: claude-opus-5-5, claude-sonnet-5-5") {
		t.Errorf("message = %q", message)
	}
	if len(f.workers.grants) != 0 || len(f.execer.commands) != 0 {
		t.Fatalf("grants %d, execs %d", len(f.workers.grants), len(f.execer.commands))
	}
	for body, want := range map[string]string{
		`{"provider":"anthropic","model":"bad model"}`:                        "invalid_model",
		`{"provider":"anthropic","model":"` + strings.Repeat("m", 129) + `"}`: "invalid_model",
		`{"provider":"anthropic","models":["claude-sonnet-5-5"]}`:             "invalid_request",
	} {
		code, raw, decoded := f.post(t, body)
		if code != http.StatusBadRequest || decoded["code"] != want {
			t.Errorf("%s: status %d: %s", body, code, raw)
		}
	}
	if len(f.workers.grants) != 0 {
		t.Fatalf("a refused request reached the worker: %+v", f.workers.grants)
	}
}

func TestModelAccessListsSavedModelsWithoutKeys(t *testing.T) {
	f := newModelChoiceFixture(t, twoModels(), true)
	response, decoded := cliRequest(t, f.server, http.MethodGet, "/v1/model-access", nil)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status %d, cache %q: %s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	providers, _ := decoded["providers"].([]any)
	if len(providers) != 1 {
		t.Fatalf("providers = %v", decoded["providers"])
	}
	p, _ := providers[0].(map[string]any)
	models, _ := p["models"].([]any)
	if p["provider"] != "anthropic" || p["source"] != "anthropic_api" || p["default_model"] != "claude-opus-5-5" ||
		len(models) != 2 || models[0] != "claude-opus-5-5" || models[1] != "claude-sonnet-5-5" {
		t.Fatalf("provider = %v", p)
	}
	if body := response.Body.String(); strings.Contains(body, "sk-ant-test") || strings.Contains(body, "https://") {
		t.Fatalf("the listing holds a key or a base URL: %s", body)
	}

	off := newModelChoiceFixture(t, twoModels(), false)
	if response, decoded := cliRequest(t, off.server, http.MethodGet, "/v1/model-access", nil); response.Code != http.StatusServiceUnavailable ||
		decoded["code"] != "model_access_unavailable" {
		t.Fatalf("without a secrets key: %d %s", response.Code, response.Body.String())
	}
}
