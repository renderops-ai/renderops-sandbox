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

// Where a key came from (Credentials.Source): Azure AI Foundry (its own kind,
// or saved as the Anthropic key before it had one) or the Anthropic API;
// other providers' keys are their provider's name.
const (
	SourceAzureFoundry = "azure_foundry"
	SourceAnthropicAPI = "anthropic_api"
)

// An Azure AI Foundry secret (kind azure_foundry): one resource and its key,
// and its deployments by the API each speaks, as the dashboard found them when
// it was saved (comma-separated, the family's default first).
const (
	foundryResource = "FOUNDRY_RESOURCE"
	foundryKey      = "FOUNDRY_API_KEY"
	// foundryAnthropicURL overrides where Claude is reached: a Foundry key
	// saved before it had its own kind keeps the base URL that worked.
	foundryAnthropicURL = "FOUNDRY_ANTHROPIC_URL"
	// foundryClaude are Claude deployments, reached with Anthropic's
	// Messages API.
	foundryClaude = "FOUNDRY_CLAUDE"
	// foundryResponses are every other family's deployments that speak
	// OpenAI's Responses API (GPT, DeepSeek, Grok, Llama...).
	foundryResponses = "FOUNDRY_RESPONSES"
)

// foundryResourceName is an Azure resource's custom subdomain.
var foundryResourceName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`)

// foundryHosts are the domains an Azure AI Foundry resource answers on.
var foundryHosts = []string{".services.ai.azure.com", ".openai.azure.com", ".cognitiveservices.azure.com"}

// authStyle is how a provider takes its key.
type authStyle int

const (
	// authByProvider: x-api-key for Anthropic's Messages API (also Foundry's
	// Claude), a bearer token for the others.
	authByProvider authStyle = iota
	// authAPIKey: the api-key header, Azure AI Foundry's OpenAI-style API.
	authAPIKey
)

// modelName is what an extra saved model may look like: deployment and model
// names, nothing a header or a log line could be bent with.
var modelName = regexp.MustCompile(`^[A-Za-z0-9._:/@-]{1,128}$`)

// ErrNoCredentials means the sandbox owner has not saved credentials for the provider.
var ErrNoCredentials = errors.New("no saved credentials for this provider")

// ErrSecretStore means the saved secret couldn't be read (the database), as
// opposed to there being none or it being unusable.
var ErrSecretStore = errors.New("saved secrets are unavailable")

// SecretStore reads a user's saved provider keys (Candidates).
type SecretStore interface {
	// ProviderSecrets are the user's saved keys of those kinds, oldest first.
	ProviderSecrets(ctx context.Context, userID string, kinds []string) ([]platform.StoredSecret, error)
}

// Store reads what the relay needs from the platform database.
type Store interface {
	SecretStore
	// ModelSandbox is the calling sandbox: its owner, state and the saved
	// key its model grant is pinned to.
	ModelSandbox(ctx context.Context, id string) (platform.ModelSandboxRef, bool, error)
}

// Credentials are a provider endpoint, its key and the models allowed with it.
type Credentials struct {
	// Provider is the family the endpoint serves, the API the sandbox calls:
	// modelapi.Anthropic, OpenAI or DeepSeek.
	Provider string
	// Kind is the saved secret's kind; ID and Name are the saved key's (one
	// of the user's Secrets-page connections, Name "" when unnamed).
	Kind string
	ID   string
	Name string
	// Source is the kind of key: SourceAzureFoundry or SourceAnthropicAPI for
	// Anthropic, otherwise the provider.
	Source  string
	BaseURL string
	APIKey  string
	auth    authStyle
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
// for Anthropic (and Azure AI Foundry's Claude), a bearer token for OpenAI and
// DeepSeek (both of DeepSeek's APIs take it), and api-key for Azure AI
// Foundry's OpenAI-style API.
func (c Credentials) authorize(header http.Header) {
	switch {
	case c.auth == authAPIKey:
		header.Set("Api-Key", c.APIKey)
	case c.Provider == modelapi.Anthropic:
		header.Set("X-Api-Key", c.APIKey)
	default:
		header.Set("Authorization", "Bearer "+c.APIKey)
	}
}

// AnthropicCredentials reads a saved Anthropic secret: either Azure AI Foundry
// (ANTHROPIC_FOUNDRY_*, saved before Foundry had a kind of its own) or the
// Anthropic API (ANTHROPIC_API_KEY), with its default model (ANTHROPIC_MODEL)
// and any more (ANTHROPIC_MODELS).
func AnthropicCredentials(values map[string]string) (Credentials, error) {
	creds := Credentials{Provider: modelapi.Anthropic, Kind: secrets.KindAnthropic, Model: values["ANTHROPIC_MODEL"]}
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
	creds := Credentials{Provider: provider, Kind: provider, Source: provider, BaseURL: baseURL, APIKey: key, Model: model}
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

// FoundryCredentials reads a saved Azure AI Foundry secret for family: its
// Claude deployments for Anthropic's Messages API (at
// https://<resource>.services.ai.azure.com/anthropic, or the saved override),
// or its other deployments for OpenAI's Responses API (at
// https://<resource>.openai.azure.com/openai/v1, key in api-key).
// ErrNoCredentials: no key, or none of family's deployments.
func FoundryCredentials(values map[string]string, family string) (Credentials, error) {
	key := values[foundryKey]
	if key == "" {
		return Credentials{}, ErrNoCredentials
	}
	resource := strings.ToLower(strings.TrimSpace(values[foundryResource]))
	if !foundryResourceName.MatchString(resource) {
		return Credentials{}, errors.New("saved Azure AI Foundry resource name is invalid")
	}
	creds := Credentials{Provider: family, Kind: secrets.KindAzureFoundry, Source: SourceAzureFoundry, APIKey: key}
	var deployments string
	switch family {
	case modelapi.Anthropic:
		deployments = values[foundryClaude]
		creds.BaseURL = "https://" + resource + ".services.ai.azure.com/anthropic"
		if override := strings.TrimRight(strings.TrimSpace(values[foundryAnthropicURL]), "/"); override != "" {
			if err := checkFoundryURL(override); err != nil {
				return Credentials{}, err
			}
			creds.BaseURL = override
		}
	case modelapi.OpenAI:
		deployments = values[foundryResponses]
		creds.BaseURL = "https://" + resource + ".openai.azure.com/openai/v1"
		creds.auth = authAPIKey
	default:
		return Credentials{}, ErrNoCredentials
	}
	models := modelList(deployments)
	if len(models) == 0 {
		return Credentials{}, ErrNoCredentials
	}
	creds.Model, creds.Models = models[0], models
	return creds, nil
}

// modelList is a saved comma-separated list of model names, each once, at
// most maxSavedModels; anything that isn't a model name is left out.
func modelList(csv string) []string {
	var models []string
	for _, m := range strings.Split(csv, ",") {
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

// checkFoundryURL accepts only an https URL on an Azure AI Foundry domain, so
// a Foundry key is never sent anywhere else.
func checkFoundryURL(raw string) error {
	if err := checkBaseURL(raw); err != nil {
		return err
	}
	u, _ := url.Parse(raw) // checkBaseURL parsed it
	host := strings.ToLower(u.Hostname())
	for _, domain := range foundryHosts {
		if strings.HasSuffix(host, domain) && len(host) > len(domain) {
			return nil
		}
	}
	return errors.New("saved Azure AI Foundry URL must be on an Azure AI Foundry domain")
}

// kindParsers read each kind of saved secret for a family.
var kindParsers = map[string]func(values map[string]string, family string) (Credentials, error){
	secrets.KindAnthropic:    func(v map[string]string, _ string) (Credentials, error) { return AnthropicCredentials(v) },
	secrets.KindOpenAI:       func(v map[string]string, _ string) (Credentials, error) { return OpenAICredentials(v) },
	secrets.KindDeepSeek:     func(v map[string]string, _ string) (Credentials, error) { return DeepSeekCredentials(v) },
	secrets.KindAzureFoundry: FoundryCredentials,
}

// familyKinds are the kinds of saved secret that can serve each family (the
// API a sandbox calls), in routing order: the provider's own key first, then
// Azure AI Foundry. A name saved with both goes to the provider's own key,
// which is also the family's default, as it was before Foundry had a kind.
var familyKinds = map[string][]string{
	modelapi.Anthropic: {secrets.KindAnthropic, secrets.KindAzureFoundry},
	modelapi.OpenAI:    {secrets.KindOpenAI, secrets.KindAzureFoundry},
	modelapi.DeepSeek:  {secrets.KindDeepSeek},
}

// Candidates returns userID's saved credentials that serve family, in routing
// order (none: nothing usable is saved): every saved key of the family's
// kinds, the provider's own keys before Azure AI Foundry resources and the
// oldest first within a kind. A user can save several of a kind, and the same
// model name on more than one: a grant that names a key (KeyByID) uses only
// that key, one that names none goes to the first that saved the model
// (Serving). A saved secret that can't be used is
// logged and skipped, so it doesn't take the others down; a store that can't
// be read is ErrSecretStore.
func Candidates(ctx context.Context, store SecretStore, key []byte, userID, family string) ([]Credentials, error) {
	kinds, ok := familyKinds[family]
	if !ok {
		return nil, fmt.Errorf("unknown provider %q", family)
	}
	saved, err := store.ProviderSecrets(ctx, userID, kinds)
	if err != nil {
		return nil, fmt.Errorf("%w: load secrets: %w", ErrSecretStore, err)
	}
	// Routing order: by kind as familyKinds lists them, oldest first within
	// a kind (the store's order, which the stable sort keeps).
	slices.SortStableFunc(saved, func(a, b platform.StoredSecret) int {
		return slices.Index(kinds, a.Kind) - slices.Index(kinds, b.Kind)
	})
	var out []Credentials
	for _, s := range saved {
		creds, err := parseSecret(key, userID, s.Kind, family, s.Ciphertext)
		if errors.Is(err, ErrNoCredentials) {
			continue
		}
		if err != nil {
			slog.Warn("saved credentials unusable, skipped", "component", "modelrelay", "user_id", userID,
				"kind", s.Kind, "secret_id", s.ID, "provider", family, "err", err)
			continue
		}
		creds.ID, creds.Name = s.ID, s.Name
		out = append(out, creds)
	}
	return out, nil
}

// parseSecret decrypts a kind secret (the kind is part of its encryption) and
// reads it for family.
func parseSecret(key []byte, userID, kind, family, ciphertext string) (Credentials, error) {
	values, err := secrets.Decrypt(key, userID, kind, ciphertext)
	if err != nil {
		return Credentials{}, err
	}
	return kindParsers[kind](values, family)
}

// KeyByID is the candidate saved as the key id (a secrets.id), and false if
// none is: the key was deleted, can't be used, or doesn't serve this family.
func KeyByID(candidates []Credentials, id string) (Credentials, bool) {
	for _, c := range candidates {
		if c.ID == id {
			return c, true
		}
	}
	return Credentials{}, false
}

// Serving is the first of candidates that saved model, and false if none did.
func Serving(candidates []Credentials, model string) (Credentials, bool) {
	for _, c := range candidates {
		if c.Allows(model) {
			return c, true
		}
	}
	return Credentials{}, false
}

// SavedModels lists every model the candidates allow, each once, in routing
// order: the family's default first.
func SavedModels(candidates []Credentials) []string {
	var models []string
	for _, c := range candidates {
		for _, m := range c.Models {
			if !slices.Contains(models, m) {
				models = append(models, m)
			}
		}
	}
	return models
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
	sandbox, found, err := r.store.ModelSandbox(req.Context(), sandboxID)
	if err != nil {
		slog.Error("model relay sandbox lookup failed", "sandbox_id", sandboxID, "err", err)
		modelapi.WriteError(w, style, http.StatusServiceUnavailable, "api_error", "sandbox lookup failed")
		return
	}
	if !found || sandbox.State != string(plane.StateActive) {
		modelapi.WriteError(w, style, http.StatusForbidden, "permission_error", "the sandbox is not active")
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
	// The key that saved the model answers (more than one kind of key can
	// serve a family: the provider's own and Azure AI Foundry).
	candidates, err := Candidates(req.Context(), r.store, r.key, sandbox.UserID, provider)
	if err != nil || len(candidates) == 0 {
		if err != nil {
			slog.Error("model relay credentials unavailable", "sandbox_id", sandboxID, "user_id", sandbox.UserID,
				"provider", provider, "err", err)
		}
		modelapi.WriteError(w, style, http.StatusForbidden, "permission_error",
			fmt.Sprintf("no usable %s credentials are saved on the Secrets page", modelapi.Name(provider)))
		return
	}
	// A grant that named a key uses that key only: never another key's
	// account, even one that saved the same model.
	if sandbox.ModelKeyID != "" {
		pinned, ok := KeyByID(candidates, sandbox.ModelKeyID)
		if !ok {
			slog.Warn("model relay pinned key unavailable", "sandbox_id", sandboxID, "user_id", sandbox.UserID,
				"provider", provider, "key_id", sandbox.ModelKeyID)
			modelapi.WriteError(w, style, http.StatusForbidden, "permission_error",
				"the key chosen for this sandbox was removed or can't be used; pick another model")
			return
		}
		candidates = []Credentials{pinned}
	}
	creds, ok := Serving(candidates, request.Model)
	if !ok {
		where := "your keys on the Secrets page"
		if sandbox.ModelKeyID != "" {
			where = "the key chosen for this sandbox"
		}
		modelapi.WriteError(w, style, http.StatusBadRequest, "invalid_request_error",
			fmt.Sprintf("model %q is not saved with %s; use one of: %s",
				request.Model, where, strings.Join(SavedModels(candidates), ", ")))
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
		"key_kind", creds.Kind, "key_id", creds.ID, "model", request.Model, "path", apiPath, "status", recorder.status,
		"duration_ms", took.Milliseconds())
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
