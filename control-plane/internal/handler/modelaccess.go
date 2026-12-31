package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/middleware"
	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/modelaccess"
	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/modelrelay"
	"github.com/renderops-ai/renderops-sandbox/shared/modelapi"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

type ModelAccessWorker interface {
	GrantModelAccess(ctx context.Context, endpoint, sandboxID string, req plane.ModelAccessRequest) (plane.ModelAccessResponse, error)
	RevokeModelAccess(ctx context.Context, endpoint, sandboxID string) error
}

type CreateModelAccessRequest struct {
	Provider string `json:"provider"`
	// Model, when set, picks one of the models saved with the provider's key
	// on the Secrets page; empty grants the key's default model.
	Model string `json:"model,omitempty"`
	// KeyID, when set, names the saved key to use (an id from GET
	// /v1/model-access): only that key answers this sandbox's model calls,
	// even when another key saved the same model. Empty: the first key that
	// saved the model answers.
	KeyID string `json:"key_id,omitempty"`
	// EnvFile, when set, has the control plane write the grant's env (plus
	// HOME=/root) to this guest file itself, and the token is left out of
	// the response. An absolute, clean path below /var/lib/spawn/.
	EnvFile string `json:"env_file,omitempty"`
}

// CreateModelAccessResponse tells the session runner how the sandbox's agent
// reaches its model. Env is ready to pass to the agent process; the token in it
// is a proxy token that works only from inside this sandbox, never a provider key.
// With env_file in the request, Token and Env are omitted and EnvFileWritten
// is true: the env is only in the guest file.
type CreateModelAccessResponse struct {
	Status         string            `json:"status"`
	RequestID      string            `json:"request_id"`
	Provider       string            `json:"provider"`
	Model          string            `json:"model"`
	BaseURL        string            `json:"base_url"`
	Token          string            `json:"token,omitempty"`
	ExpiresAt      time.Time         `json:"expires_at"`
	Env            map[string]string `json:"env,omitempty"`
	EnvFile        string            `json:"env_file,omitempty"`
	EnvFileWritten bool              `json:"env_file_written,omitempty"`
	// KeyID, KeyName and KeySource are the saved key that answers for the
	// model (the one named, else the first that saved it); KeyName is
	// omitted when the key is unnamed.
	KeyID     string `json:"key_id"`
	KeyName   string `json:"key_name,omitempty"`
	KeySource string `json:"key_source"`
}

// CreateModelAccessHandler serves POST /v1/sandboxes/{sandboxID}/model-access:
// it checks the caller owns the active sandbox and saved credentials for the
// provider, then has the sandbox's worker open its model proxy
// (modelaccess.Granter) for a fresh proxy token. With env_file it then writes
// the env into the guest through execer (one quiet exec, never recorded as a
// run or a usage log) and keeps the token out of the response.
func CreateModelAccessHandler(sandboxes plane.Service, placements TerminalPlacementResolver, workers ModelAccessWorker, store modelaccess.KeyStore, secretsKey []byte, execer FileExecer) http.HandlerFunc {
	granter := &modelaccess.Granter{Sandboxes: sandboxes, Placements: placements, Workers: workers, Store: store, SecretsKey: secretsKey}
	return func(w http.ResponseWriter, r *http.Request) {
		requestID := middleware.RequestIDFromContext(r.Context())
		auth, ok := middleware.AuthFromContext(r.Context())
		if !ok {
			writeTerminalError(w, http.StatusUnauthorized, "unauthorized", "authentication is required", requestID)
			return
		}
		if len(secretsKey) == 0 {
			writeTerminalError(w, http.StatusServiceUnavailable, "model_access_unavailable", "model access is not configured on this server", requestID)
			return
		}
		request := CreateModelAccessRequest{Provider: "anthropic"}
		if r.Body != nil && r.ContentLength != 0 {
			if err := decodeJSON(w, r, &request); err != nil {
				writeTerminalError(w, http.StatusBadRequest, "invalid_request", "invalid model access request", requestID)
				return
			}
		}
		if !modelapi.Known(request.Provider) {
			writeTerminalError(w, http.StatusBadRequest, "invalid_provider", "provider must be anthropic, openai or deepseek", requestID)
			return
		}
		if request.Model != "" && !modelrelay.ValidModelName(request.Model) {
			writeTerminalError(w, http.StatusBadRequest, "invalid_model",
				"model must be a model or deployment name (letters, digits and . _ : / @ -, at most 128)", requestID)
			return
		}
		if request.KeyID != "" && !validKeyID(request.KeyID) {
			writeTerminalError(w, http.StatusBadRequest, "invalid_key", "key_id must be a key id from GET /v1/model-access", requestID)
			return
		}
		if request.EnvFile != "" {
			if err := modelaccess.ValidateEnvFilePath(request.EnvFile); err != nil {
				writeTerminalError(w, http.StatusBadRequest, "invalid_env_file", err.Error(), requestID)
				return
			}
			if execer == nil {
				writeTerminalError(w, http.StatusNotImplemented, "env_file_unsupported", "env_file is not supported on this server", requestID)
				return
			}
		}

		token, err := modelaccess.NewToken()
		if err != nil {
			writeTerminalError(w, http.StatusInternalServerError, "model_access_failed", "failed to create a proxy token", requestID)
			return
		}
		sandboxID := r.PathValue("sandboxID")
		grant, err := granter.GrantModel(r.Context(), auth.TenantID, sandboxID, request.Provider, request.Model, request.KeyID, token)
		if err != nil {
			status, code, message := modelAccessError(err)
			if errors.Is(err, modelaccess.ErrCredentialsMissing) {
				message = "save your " + modelapi.Name(request.Provider) + " credentials on the Secrets page first"
			}
			var notSaved *modelaccess.ModelNotAllowedError
			if errors.As(err, &notSaved) {
				where := "your " + modelapi.Name(request.Provider) + " keys on the Secrets page"
				if request.KeyID != "" {
					where = "that key"
				}
				message = fmt.Sprintf("%s isn't saved with %s (saved: %s)",
					notSaved.Model, where, strings.Join(notSaved.Saved, ", "))
			}
			slog.Warn("model access grant refused", "request_id", requestID, "sandbox_id", sandboxID, "code", code, "err", err)
			writeTerminalError(w, status, code, message, requestID)
			return
		}

		response := CreateModelAccessResponse{
			Status:    "success",
			RequestID: requestID,
			Provider:  grant.Provider,
			Model:     grant.Model,
			BaseURL:   grant.BaseURL,
			Token:     grant.Token,
			ExpiresAt: grant.ExpiresAt,
			Env:       grant.Env,
			KeyID:     grant.KeyID,
			KeyName:   grant.KeyName,
			KeySource: grant.KeySource,
		}
		if request.EnvFile != "" {
			exec := func(ctx context.Context, command string, timeoutS int) (plane.ExecResult, error) {
				return execer.ExecIfActive(ctx, sandboxID, command, timeoutS, plane.ExecOptions{Quiet: true})
			}
			if err := modelaccess.WriteEnvFile(r.Context(), exec, request.EnvFile, grant.Env); err != nil {
				// The grant stays: its token is in no response, and the next
				// grant replaces it. err never holds the token (the script
				// prints nothing of the content).
				slog.Error("model access env file write failed", "request_id", requestID, "sandbox_id", sandboxID,
					"env_file", request.EnvFile, "err", err)
				if errors.Is(err, plane.ErrSandboxNotActive) {
					writeTerminalError(w, http.StatusConflict, "sandbox_not_active", "sandbox must be active to grant model access", requestID)
					return
				}
				writeTerminalError(w, http.StatusBadGateway, "env_file_failed", "failed to write the env file in the sandbox", requestID)
				return
			}
			slog.Info("model access env file written", "request_id", requestID, "sandbox_id", sandboxID, "env_file", request.EnvFile)
			response.Token = ""
			response.Env = nil
			response.EnvFile = request.EnvFile
			response.EnvFileWritten = true
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusCreated)
		if err := json.NewEncoder(w).Encode(response); err != nil {
			slog.Warn("model access response write failed", "request_id", requestID, "sandbox_id", sandboxID, "err", err)
		}
	}
}

// modelAccessError maps a modelaccess.Granter error to the HTTP status, code
// and message this endpoint returned before the grant core was extracted.
func modelAccessError(err error) (int, string, string) {
	switch {
	case errors.Is(err, modelaccess.ErrUnavailable):
		return http.StatusServiceUnavailable, "model_access_unavailable", "model access is not configured on this server"
	case errors.Is(err, modelaccess.ErrInvalidProvider):
		return http.StatusBadRequest, "invalid_provider", "provider must be anthropic, openai or deepseek"
	case errors.Is(err, modelaccess.ErrSandboxNotFound):
		return http.StatusNotFound, "sandbox_not_found", "sandbox not found"
	case errors.Is(err, modelaccess.ErrSandboxNotActive):
		return http.StatusConflict, "sandbox_not_active", "sandbox must be active to grant model access"
	case errors.Is(err, modelaccess.ErrCredentialsMissing):
		return http.StatusConflict, "credentials_missing", "save a key for this provider on the Secrets page first (for Claude: Anthropic or Azure AI Foundry)"
	case errors.Is(err, modelaccess.ErrModelNotAllowed):
		return http.StatusBadRequest, "model_not_allowed", "the model isn't saved with the key on the Secrets page"
	case errors.Is(err, modelaccess.ErrKeyNotFound):
		return http.StatusNotFound, "key_not_found", "that key isn't one of your saved keys for this provider (removed, or it can't be used)"
	case errors.Is(err, modelaccess.ErrNotPlaced):
		return http.StatusConflict, "sandbox_not_placed", "sandbox worker placement is unavailable"
	case errors.Is(err, modelaccess.ErrPlacement):
		return http.StatusServiceUnavailable, "placement_unavailable", "sandbox worker placement is unavailable"
	case errors.Is(err, modelaccess.ErrWorker):
		return http.StatusBadGateway, "model_access_failed", "worker failed to open the model proxy"
	default:
		return http.StatusInternalServerError, "model_access_failed", "failed to grant model access"
	}
}

// ModelAccessProvider is one saved key serving a provider's API and the models
// it allows. One key can serve two (an Azure AI Foundry resource: its Claude
// deployments for anthropic, the others for openai), and two keys can serve
// one; the entries come in routing order.
type ModelAccessProvider struct {
	Provider string `json:"provider"`
	// Source is the kind of key: azure_foundry or anthropic_api for
	// anthropic, azure_foundry for an openai entry from Foundry, otherwise
	// the provider.
	Source string `json:"source"`
	// ID is the saved key's id: a grant's key_id names it.
	ID string `json:"id"`
	// Name is the user's name for the key on the Secrets page (a user can
	// save several of a kind), omitted when unnamed.
	Name         string   `json:"name,omitempty"`
	DefaultModel string   `json:"default_model"`
	Models       []string `json:"models"`
}

// listedKeys are provider's entries: one per key that serves it, in routing
// order, each with every model it saved, its default first. The same name can
// be under two keys: a grant naming the key (key_id) uses that one, a grant
// naming none the first listed with the model. A key with no models isn't
// listed.
func listedKeys(provider string, candidates []modelrelay.Credentials) []ModelAccessProvider {
	var out []ModelAccessProvider
	for _, creds := range candidates {
		if len(creds.Models) == 0 {
			continue
		}
		out = append(out, ModelAccessProvider{Provider: provider, Source: creds.Source, ID: creds.ID, Name: creds.Name,
			DefaultModel: creds.Models[0], Models: slices.Clone(creds.Models)})
	}
	return out
}

// validKeyID reports whether id looks like a saved key's id: a canonical
// lowercase uuid, the only form GET /v1/model-access lists.
func validKeyID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

// ListModelAccessResponse lists the caller's saved provider keys.
type ListModelAccessResponse struct {
	Status    string                `json:"status"`
	RequestID string                `json:"request_id"`
	Providers []ModelAccessProvider `json:"providers"`
}

// ListModelAccessHandler serves GET /v1/model-access: the provider keys the
// caller saved on the Secrets page and the models each allows (the default
// first), so a client can offer a choice before it grants one. Never a key or
// a base URL. A key that can't be used is left out; a store that can't be read
// answers 503, so a client keeps what it had.
func ListModelAccessHandler(store modelrelay.SecretStore, secretsKey []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		requestID := middleware.RequestIDFromContext(r.Context())
		auth, ok := middleware.AuthFromContext(r.Context())
		if !ok {
			writeTerminalError(w, http.StatusUnauthorized, "unauthorized", "authentication is required", requestID)
			return
		}
		if len(secretsKey) == 0 {
			writeTerminalError(w, http.StatusServiceUnavailable, "model_access_unavailable", "model access is not configured on this server", requestID)
			return
		}
		providers := []ModelAccessProvider{}
		for _, provider := range []string{modelapi.Anthropic, modelapi.OpenAI, modelapi.DeepSeek} {
			candidates, err := modelrelay.Candidates(r.Context(), store, secretsKey, auth.TenantID, provider)
			if err != nil {
				slog.Error("model access listing failed", "request_id", requestID, "provider", provider, "err", err)
				writeTerminalError(w, http.StatusServiceUnavailable, "model_access_unavailable", "saved keys couldn't be read; try again", requestID)
				return
			}
			providers = append(providers, listedKeys(provider, candidates)...)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if err := json.NewEncoder(w).Encode(ListModelAccessResponse{Status: "success", RequestID: requestID, Providers: providers}); err != nil {
			slog.Warn("model access listing write failed", "request_id", requestID, "err", err)
		}
	}
}

// DeleteModelAccessHandler serves DELETE /v1/sandboxes/{sandboxID}/model-access.
func DeleteModelAccessHandler(sandboxes plane.Service, placements TerminalPlacementResolver, workers ModelAccessWorker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		requestID := middleware.RequestIDFromContext(r.Context())
		auth, ok := middleware.AuthFromContext(r.Context())
		if !ok {
			writeTerminalError(w, http.StatusUnauthorized, "unauthorized", "authentication is required", requestID)
			return
		}
		sandboxID := r.PathValue("sandboxID")
		sandbox, found := sandboxes.GetSession(r.Context(), sandboxID)
		if !found || sandbox.UserID != auth.TenantID {
			writeTerminalError(w, http.StatusNotFound, "sandbox_not_found", "sandbox not found", requestID)
			return
		}
		placement, err := placements.Placement(r.Context(), sandboxID)
		if err != nil {
			// Not placed means no worker holds a grant for it.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		workerCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		if err := workers.RevokeModelAccess(workerCtx, placement.Endpoint, sandboxID); err != nil {
			slog.Error("worker model access revoke failed", "request_id", requestID, "sandbox_id", sandboxID, "err", err)
			writeTerminalError(w, http.StatusBadGateway, "model_access_failed", "worker failed to close the model proxy", requestID)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
