// Package modelapi is what the worker's model proxy and the control plane's
// model relay agree on for each provider: the API calls a sandbox's agent may
// make, the request headers that go with them, and the shape of an error.
//
// A sandbox reaches its provider at the proxy's root (172.16.0.1:7081) with the
// provider's own paths: Claude Code calls v1/messages, Codex and OpenCode call
// v1/responses (OpenAI) or responses / chat/completions (DeepSeek), and Claude
// Code on a DeepSeek key calls DeepSeek's Anthropic API under anthropic/.
// Everything else is refused, and only the listed headers are passed on: the
// guest's Authorization / X-Api-Key carry its proxy token, never a provider
// key, and billing or account headers (OpenAI-Organization, ChatGPT-Account-Id)
// are the relay's to set.
package modelapi

import (
	"encoding/json"
	"net/http"
)

// The providers a sandbox can be granted, by Secrets-page kind.
const (
	Anthropic = "anthropic"
	OpenAI    = "openai"
	DeepSeek  = "deepseek"
)

// Style is an API's request and error format.
type Style int

const (
	// AnthropicStyle is the Messages API.
	AnthropicStyle Style = iota
	// OpenAIStyle is the Responses and Chat Completions APIs.
	OpenAIStyle
)

var (
	anthropicHeaders = []string{"Accept", "Anthropic-Beta", "Anthropic-Version", "Content-Type", "User-Agent"}
	// Codex's and OpenCode's session headers keep a conversation on one
	// upstream (prompt caching); X-Codex-Turn-State is echoed back by the API.
	openAIHeaders = []string{"Accept", "Content-Type", "User-Agent",
		"Originator", "Session-Id", "Thread-Id", "X-Client-Request-Id",
		"X-Codex-Turn-State", "X-Codex-Turn-Metadata", "X-Codex-Window-Id",
		"X-Session-Affinity", "X-Session-Id"}
)

type route struct {
	path  string
	style Style
}

// routes are the POST paths each provider serves. Anthropic paths also take
// ?beta=true (Claude Code's beta endpoints); nothing else takes a query.
var routes = map[string][]route{
	Anthropic: {
		{"v1/messages", AnthropicStyle},
		{"v1/messages/count_tokens", AnthropicStyle},
	},
	OpenAI: {
		{"v1/responses", OpenAIStyle},
	},
	DeepSeek: {
		{"responses", OpenAIStyle},
		{"chat/completions", OpenAIStyle},
		{"anthropic/v1/messages", AnthropicStyle},
		{"anthropic/v1/messages/count_tokens", AnthropicStyle},
	},
}

// Known reports whether provider can be granted.
func Known(provider string) bool {
	_, ok := routes[provider]
	return ok
}

// Name is provider as people know it, for messages.
func Name(provider string) string {
	switch provider {
	case Anthropic:
		return "Anthropic"
	case OpenAI:
		return "OpenAI"
	case DeepSeek:
		return "DeepSeek"
	}
	return provider
}

// Route reports whether a POST to path (no leading slash) with rawQuery is an
// allowed call to provider, and the API style it uses.
func Route(provider, path, rawQuery string) (Style, bool) {
	for _, r := range routes[provider] {
		if r.path != path {
			continue
		}
		if rawQuery != "" && (r.style != AnthropicStyle || rawQuery != "beta=true") {
			return 0, false
		}
		return r.style, true
	}
	return 0, false
}

// DefaultStyle is the style to answer in before a request's route is known.
func DefaultStyle(provider string) Style {
	if provider == Anthropic {
		return AnthropicStyle
	}
	return OpenAIStyle
}

// Headers returns the request headers passed on for a call in style.
func (s Style) Headers() []string {
	if s == AnthropicStyle {
		return anthropicHeaders
	}
	return openAIHeaders
}

// WriteError answers in style's error shape, so the agent shows the message.
// kind is an error type both APIs use (invalid_request_error,
// authentication_error, permission_error, not_found_error, rate_limit_error,
// api_error, request_too_large).
func WriteError(w http.ResponseWriter, style Style, status int, kind, message string) {
	body := map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": message}}
	if style == OpenAIStyle {
		body = map[string]any{"error": map[string]any{"type": kind, "message": message, "param": nil, "code": nil}}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
