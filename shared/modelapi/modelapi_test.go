package modelapi

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func TestRoute(t *testing.T) {
	tests := []struct {
		provider, path, query string
		style                 Style
		ok                    bool
	}{
		{Anthropic, "v1/messages", "", AnthropicStyle, true},
		{Anthropic, "v1/messages", "beta=true", AnthropicStyle, true},
		{Anthropic, "v1/messages/count_tokens", "", AnthropicStyle, true},
		{Anthropic, "v1/messages", "beta=false", 0, false},
		{Anthropic, "v1/responses", "", 0, false},
		{OpenAI, "v1/responses", "", OpenAIStyle, true},
		{OpenAI, "v1/responses", "beta=true", 0, false}, // only Anthropic paths take a query
		{OpenAI, "v1/chat/completions", "", 0, false},
		{OpenAI, "v1/models", "", 0, false},
		{OpenAI, "v1/images/generations", "", 0, false},
		{DeepSeek, "responses", "", OpenAIStyle, true},
		{DeepSeek, "chat/completions", "", OpenAIStyle, true},
		{DeepSeek, "anthropic/v1/messages", "beta=true", AnthropicStyle, true},
		{DeepSeek, "v1/messages", "", 0, false},
		{"mistral", "v1/chat/completions", "", 0, false},
	}
	for _, tt := range tests {
		style, ok := Route(tt.provider, tt.path, tt.query)
		if ok != tt.ok || (ok && style != tt.style) {
			t.Errorf("Route(%q, %q, %q) = %v, %v; want %v, %v", tt.provider, tt.path, tt.query, style, ok, tt.style, tt.ok)
		}
	}
	for _, p := range []string{Anthropic, OpenAI, DeepSeek} {
		if !Known(p) {
			t.Errorf("Known(%q) = false", p)
		}
	}
	if Known("mistral") {
		t.Error("Known(mistral) = true")
	}
}

// Neither style passes on the guest's credentials or account headers.
func TestHeadersNeverCarryCredentials(t *testing.T) {
	for _, style := range []Style{AnthropicStyle, OpenAIStyle} {
		for _, h := range style.Headers() {
			switch h {
			case "Authorization", "X-Api-Key", "Cookie", "Openai-Organization", "Openai-Project", "Chatgpt-Account-Id":
				t.Errorf("style %v forwards %s", style, h)
			}
		}
	}
}

func TestWriteErrorShapes(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, AnthropicStyle, 404, "not_found_error", "nope")
	var anthropic struct {
		Type  string
		Error struct{ Type, Message string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &anthropic); err != nil || anthropic.Type != "error" ||
		anthropic.Error.Type != "not_found_error" || anthropic.Error.Message != "nope" || rec.Code != 404 {
		t.Fatalf("anthropic error = %d %s (%v)", rec.Code, rec.Body, err)
	}

	rec = httptest.NewRecorder()
	WriteError(rec, OpenAIStyle, 401, "authentication_error", "bad token")
	var openai struct {
		Error struct{ Type, Message string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &openai); err != nil || openai.Error.Type != "authentication_error" ||
		openai.Error.Message != "bad token" || rec.Code != 401 || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("openai error = %d %s (%v)", rec.Code, rec.Body, err)
	}
}
