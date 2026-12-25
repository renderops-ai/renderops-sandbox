// Package modelrelay is the control plane's half of the model proxy. Worker
// model proxies (internal/modelproxy) forward a sandbox's model requests here
// with the worker token; the relay looks up the sandbox owner's provider
// credentials (saved encrypted on the Secrets page), adds the key and forwards
// to the provider. Provider keys never leave the control plane: not to the
// worker, not to the guest.
package modelrelay

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/renderops-ai/renderops-sandbox/control-plane/internal/secrets"
	"github.com/renderops-ai/renderops-sandbox/db/platform"
	"github.com/renderops-ai/renderops-sandbox/shared/modelapi"
	"github.com/renderops-ai/renderops-sandbox/shared/plane"
)

const (
	// The models used when a saved secret names none.
	DefaultAnthropicModel = "claude-opus-5-5"
	DefaultOpenAIModel    = "gpt-6.1-sol"
	DefaultDeepSeekModel  = "deepseek-flash"

	defaultAnthropicURL = "https://api.anthropic.com"
	// OpenAI base URLs include /v1, like OPENAI_BASE_URL everywhere else.
	defaultOpenAIURL   = "https://api.openai.com/v1"
	defaultDeepSeekURL = "https://api.deepseek.com"

	maxRequestBody        = 32 << 20
	maxConcurrentPerSbx   = 4
	requestTimeout        = 30 * time.Minute
	responseHeaderTimeout = 10 * time.Minute

	// maxSavedModels bounds the models one key may allow, the default included.
	maxSavedModels = 16
)

// Where an Anthropic key came from (Credentials.Source); other providers' keys
// are their provider's name.
const (
	SourceAzureFoundry = "azure_foundry"
	SourceAnthropicAPI = "anthropic_api"
)

// modelName is what an extra saved model may look like: deployment and model
// names, nothing a header or a log line could be bent with.
var modelName = regexp.MustCompile(`^[A-Za-z0-9._:/@-]{1,128}$`)

// ErrNoCredentials means the sandbox owner has not saved credentials for the provider.
var ErrNoCredentials = errors.New("no saved credentials for this provider")

// ErrSecretStore means the saved secret couldn't be read (the database), as
// opposed to there being none or it being unusable.
var ErrSecretStore = errors.New("saved secrets are unavailable")

// Store reads what the relay needs from the platform database.
type Store interface {
	GetSandbox(ctx context.Context, id string) (platform.SandboxRef, bool, error)
	ProviderSecret(ctx context.Context, userID, kind string) (string, bool, error)
}

// Credentials are a provider endpoint, its key and the models allowed with it.
type Credentials struct {
	Provider string // modelapi.Anthropic, OpenAI or DeepSeek
	// Source is the kind of key: SourceAzureFoundry or SourceAnthropicAPI for
	// Anthropic, otherwise the provider.
	Source  string
	BaseURL string
	APIKey  string
	// Model is the default model: the one saved as <P>_MODEL, or the
	// provider's default.
	Model string
	// Models are every model allowed: Model first, then those saved as
	// <P>_MODELS.
	Models []string
}

// ValidModelName reports whether name looks like a model or deployment name.
func ValidModelName(name string) bool { return modelName.MatchString(name) }

// Allows reports whether model is one of the saved models.
func (c Credentials) Allows(model string) bool {
	return slices.Contains(c.Models, model)
}

// savedModels is the allowed list: the default, then the extra models saved
// comma-separated, de-duplicated, at most maxSavedModels in all. An extra that
// isn't a model name is left out (the dashboard checks them when they're
// saved); the default is kept as saved, as it always was.
func savedModels(model, extra string) []string {
	models := []string{model}
	for _, m := range strings.Split(extra, ",") {
		m = strings.TrimSpace(m)
		if len(models) == maxSavedModels {
			break
		}
		if modelName.MatchString(m) && !slices.Contains(models, m) {
			models = append(models, m)
		}
	}
	return models
}

// upstream is the provider URL for apiPath, the path the sandbox called. A
// saved OpenAI base URL ends in /v1, and the sandbox calls v1/responses.
func (c Credentials) upstream(apiPath string) (*url.URL, error) {
	if c.Provider == modelapi.OpenAI {
		apiPath = strings.TrimPrefix(apiPath, "v1/")
	}
	return url.Parse(strings.TrimRight(c.BaseURL, "/") + "/" + apiPath)
}

// authorize adds the provider key the way the provider takes it: x-api-key
// for Anthropic (and Azure AI Foundry), a bearer token for OpenAI and
// DeepSeek (both of DeepSeek's APIs take it).
func (c Credentials) authorize(header http.Header) {
	if c.Provider == modelapi.Anthropic {
		header.Set("X-Api-Key", c.APIKey)
		return
	}
	header.Set("Authorization", "Bearer "+c.APIKey)
}

// AnthropicCredentials reads a saved Anthropic secret: either Azure AI Foundry
// (ANTHROPIC_FOUNDRY_*) or the Anthropic API (ANTHROPIC_API_KEY), with its
// default model (ANTHROPIC_MODEL) and any more (ANTHROPIC_MODELS).
func AnthropicCredentials(values map[string]string) (Credentials, error) {
	creds := Credentials{Provider: modelapi.Anthropic, Model: values["ANTHROPIC_MODEL"]}
	switch {
	case values["ANTHROPIC_FOUNDRY_API_KEY"] != "":
		creds.Source = SourceAzureFoundry
		creds.BaseURL, creds.APIKey = values["ANTHROPIC_FOUNDRY_BASE_URL"], values["ANTHROPIC_FOUNDRY_API_KEY"]
	case values["ANTHROPIC_API_KEY"] != "":
		creds.Source = SourceAnthropicAPI
		creds.BaseURL, creds.APIKey = values["ANTHROPIC_BASE_URL"], values["ANTHROPIC_API_KEY"]
		if creds.BaseURL == "" {
			creds.BaseURL = defaultAnthropicURL
		}
	default:
		return Credentials{}, ErrNoCredentials
	}
	if creds.Model == "" {
		creds.Model = DefaultAnthropicModel
	}
	creds.Models = savedModels(creds.Model, values["ANTHROPIC_MODELS"])
	return creds, checkBaseURL(creds.BaseURL)
}

// OpenAICredentials reads a saved OpenAI secret: OPENAI_API_KEY, and
// optionally OPENAI_BASE_URL (with /v1), OPENAI_MODEL and OPENAI_MODELS.
func OpenAICredentials(values map[string]string) (Credentials, error) {
	return keyedCredentials(modelapi.OpenAI, values["OPENAI_API_KEY"], values["OPENAI_BASE_URL"], values["OPENAI_MODEL"],
		values["OPENAI_MODELS"], defaultOpenAIURL, DefaultOpenAIModel)
}

// DeepSeekCredentials reads a saved DeepSeek secret: DEEPSEEK_API_KEY, and
// optionally DEEPSEEK_BASE_URL (without /v1; its Anthropic API is under
// /anthropic), DEEPSEEK_MODEL and DEEPSEEK_MODELS.
func DeepSeekCredentials(values map[string]string) (Credentials, error) {
	return keyedCredentials(modelapi.DeepSeek, values["DEEPSEEK_API_KEY"], values["DEEPSEEK_BASE_URL"], values["DEEPSEEK_MODEL"],
		values["DEEPSEEK_MODELS"], defaultDeepSeekURL, DefaultDeepSeekModel)
}

func keyedCredentials(provider, key, baseURL, model, extra, defaultURL, defaultModel string) (Credentials, error) {
	if key == "" {
		return Credentials{}, ErrNoCredentials
	}
	creds := Credentials{Provider: provider, Source: provider, BaseURL: baseURL, APIKey: key, Model: model}
	if creds.BaseURL == "" {
		creds.BaseURL = defaultURL
	}
	if creds.Model == "" {
		creds.Model = defaultModel
	}
	creds.Models = savedModels(creds.Model, extra)
	return creds, checkBaseURL(creds.BaseURL)
}

func checkBaseURL(raw string) error {
	base, err := url.Parse(raw)
	if err != nil || base.Scheme != "https" || base.Host == "" {
		return errors.New("saved base URL must be an absolute https URL")
	}
	return nil
}

// credentialParsers read each provider's saved secret, by kind.
var credentialParsers = map[string]func(map[string]string) (Credentials, error){
	modelapi.Anthropic: AnthropicCredentials,
	modelapi.OpenAI:    OpenAICredentials,
	modelapi.DeepSeek:  DeepSeekCredentials,
}

// Load returns the credentials userID saved for provider (a Secrets-page kind).
func Load(ctx context.Context, store Store, key []byte, userID, provider string) (Credentials, error) {
	parse, ok := credentialParsers[provider]
	if !ok {
		return Credentials{}, fmt.Errorf("unknown provider %q", provider)
	}
	ciphertext, found, err := store.ProviderSecret(ctx, userID, provider)
	if err != nil {
		return Credentials{}, fmt.Errorf("%w: load secret: %w", ErrSecretStore, err)
	}
	if !found {
		return Credentials{}, ErrNoCredentials
	}
	values, err := secrets.Decrypt(key, userID, provider, ciphertext)
	if err != nil {
		return Credentials{}, err
	}
	return parse(values)
}

// LoadAnthropic returns the Anthropic credentials userID saved.
func LoadAnthropic(ctx context.Context, store Store, key []byte, userID string) (Credentials, error) {
	return Load(ctx, store, key, userID, secrets.KindAnthropic)
}

type Relay struct {
	store       Store
	key         []byte
	workerToken string
	transport   http.RoundTripper
	now         func() time.Time

	mu       sync.Mutex
	inflight map[string]int // by sandbox ID

	// count, when set, is told every relayed request (the admin page's
	// Model relay panel).
	count func(userID string, status int, took time.Duration)
}

// CountRequests sets what every relayed request is reported to.
func (r *Relay) CountRequests(count func(userID string, status int, took time.Duration)) {
	r.count = count
}

func New(store Store, key []byte, workerToken string) *Relay {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = responseHeaderTimeout
	return &Relay{store: store, key: key, workerToken: workerToken, transport: transport, now: time.Now, inflight: map[string]int{}}
}

func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	started := r.now()
	if r.workerToken == "" || !validBearer(req.Header.Get("Authorization"), r.workerToken) {
		modelapi.WriteError(w, modelapi.AnthropicStyle, http.StatusUnauthorized, "authentication_error", "worker authentication required")
		return
	}
	provider, apiPath, ok := strings.Cut(strings.TrimPrefix(req.URL.Path, plane.RouteModelRelay), "/")
	style, allowed := modelapi.Route(provider, apiPath, req.URL.RawQuery)
	if !ok || req.Method != http.MethodPost || !allowed {
		modelapi.WriteError(w, modelapi.DefaultStyle(provider), http.StatusNotFound, "not_found_error", "only model requests are relayed")
		return
	}
	sandboxID := req.Header.Get(plane.SandboxIDHeader)
	sandbox, found, err := r.store.GetSandbox(req.Context(), sandboxID)
	if err != nil {
		slog.Error("model relay sandbox lookup failed", "sandbox_id", sandboxID, "err", err)
		modelapi.WriteError(w, style, http.StatusServiceUnavailable, "api_error", "sandbox lookup failed")
		return
	}
	if !found || sandbox.State != string(plane.StateActive) {
		modelapi.WriteError(w, style, http.StatusForbidden, "permission_error", "the sandbox is not active")
		return
	}
	creds, err := Load(req.Context(), r.store, r.key, sandbox.UserID, provider)
	if err != nil {
		if !errors.Is(err, ErrNoCredentials) {
			slog.Error("model relay credentials unusable", "sandbox_id", sandboxID, "user_id", sandbox.UserID,
				"provider", provider, "err", err)
		}
		modelapi.WriteError(w, style, http.StatusForbidden, "permission_error",
			fmt.Sprintf("no usable %s credentials are saved on the Secrets page", modelapi.Name(provider)))
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxRequestBody))
	if err != nil {
		modelapi.WriteError(w, style, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
		return
	}
	// Every API here names its model at the top level of the body.
	var request struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		modelapi.WriteError(w, style, http.StatusBadRequest, "invalid_request_error", "request body must be JSON")
		return
	}
	if !creds.Allows(request.Model) {
		modelapi.WriteError(w, style, http.StatusBadRequest, "invalid_request_error",
			fmt.Sprintf("model %q is not saved with this key on the Secrets page; use one of: %s",
				request.Model, strings.Join(creds.Models, ", ")))
		return
	}
	target, err := creds.upstream(apiPath)
	if err != nil {
		slog.Error("model relay upstream URL invalid", "sandbox_id", sandboxID, "provider", provider, "err", err)
		modelapi.WriteError(w, style, http.StatusForbidden, "permission_error", "the saved base URL is invalid")
		return
	}
	target.RawQuery = req.URL.RawQuery
	if !r.acquire(sandboxID) {
		modelapi.WriteError(w, style, http.StatusTooManyRequests, "rate_limit_error", "too many concurrent model requests from this sandbox")
		return
	}
	defer r.release(sandboxID)

	ctx, cancel := context.WithTimeout(req.Context(), requestTimeout)
	defer cancel()
	recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(out *httputil.ProxyRequest) {
			out.Out.URL = target
			out.Out.Host = target.Host
			// Only the call's own headers go on; the worker's auth and anything
			// else the guest set are dropped.
			header := make(http.Header)
			for _, name := range style.Headers() {
				if values := out.In.Header.Values(name); len(values) > 0 {
					header[name] = values
				}
			}
			creds.authorize(header)
			out.Out.Header = header
			out.Out.Body = io.NopCloser(bytes.NewReader(body))
			out.Out.ContentLength = int64(len(body))
		},
		Transport:     r.transport,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			slog.Warn("model relay upstream failed", "sandbox_id", sandboxID, "provider", provider, "err", err)
			modelapi.WriteError(w, style, http.StatusBadGateway, "api_error", "model provider unavailable")
		},
	}
	proxy.ServeHTTP(recorder, req.WithContext(ctx))
	took := r.now().Sub(started)
	slog.Info("model relay request", "sandbox_id", sandboxID, "user_id", sandbox.UserID, "provider", provider,
		"model", request.Model, "path", apiPath, "status", recorder.status, "duration_ms", took.Milliseconds())
	if r.count != nil {
		r.count(sandbox.UserID, recorder.status, took)
	}
}

func (r *Relay) acquire(sandboxID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inflight[sandboxID] >= maxConcurrentPerSbx {
		return false
	}
	r.inflight[sandboxID]++
	return true
}

func (r *Relay) release(sandboxID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inflight[sandboxID]--; r.inflight[sandboxID] <= 0 {
		delete(r.inflight, sandboxID)
	}
}

func validBearer(header, token string) bool {
	provided, ok := strings.CutPrefix(header, "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(provided), []byte(token)) == 1
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(status int) {
	s.status = status
	s.ResponseWriter.WriteHeader(status)
}

// Flush keeps streamed responses (server-sent events) flowing as they arrive.
// The writer is wrapped (the request logger has no Flush of its own), so this
// flushes through http.ResponseController, which unwraps until it finds one.
func (s *statusRecorder) Flush() {
	_ = http.NewResponseController(s.ResponseWriter).Flush()
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }
