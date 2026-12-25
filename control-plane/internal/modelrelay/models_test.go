package modelrelay

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// A key can allow more models (ANTHROPIC_MODELS): the relay forwards any of
// them and refuses the rest, naming the saved ones.
func TestRelayAllowsEverySavedModel(t *testing.T) {
	// newSetup rewrites the values it saves, so each gets its own.
	saved := func() map[string]string {
		values := foundry()
		values["ANTHROPIC_MODELS"] = "claude-sonnet-5-5, claude-haiku-5-5"
		return values
	}
	for _, model := range []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"} {
		s := newSetup(t, "active", saved())
		w := httptest.NewRecorder()
		s.relay.ServeHTTP(w, relayRequest(workerToken, "anthropic/v1/messages", model))
		if w.Code != http.StatusOK || !strings.Contains(s.seenBody, `"model":"`+model+`"`) {
			t.Fatalf("%s: status %d, upstream body %q", model, w.Code, s.seenBody)
		}
	}
	s := newSetup(t, "active", saved())
	w := httptest.NewRecorder()
	s.relay.ServeHTTP(w, relayRequest(workerToken, "anthropic/v1/messages", "claude-opus-5-5-fast"))
	if w.Code != http.StatusBadRequest || s.seen != nil {
		t.Fatalf("unsaved model: status %d, reached the provider %v", w.Code, s.seen != nil)
	}
	if !strings.Contains(w.Body.String(), "claude-opus-5-5, claude-sonnet-5-5, claude-haiku-5-5") {
		t.Fatalf("refusal doesn't name the saved models: %s", w.Body.String())
	}
}

func TestSavedModels(t *testing.T) {
	long := strings.Repeat("m", 129)
	cases := []struct {
		name   string
		values map[string]string
		want   []string
		source string
	}{
		{"one model, as before", map[string]string{
			"ANTHROPIC_FOUNDRY_BASE_URL": "https://res.services.ai.azure.com/anthropic",
			"ANTHROPIC_FOUNDRY_API_KEY":  "k",
			"ANTHROPIC_MODEL":            "claude-opus-5-5",
		}, []string{"claude-opus-5-5"}, SourceAzureFoundry},
		{"the default when none is saved", map[string]string{"ANTHROPIC_API_KEY": "k"}, []string{DefaultAnthropicModel}, SourceAnthropicAPI},
		{"extras trimmed, de-duplicated, odd ones left out", map[string]string{
			"ANTHROPIC_API_KEY": "k", "ANTHROPIC_MODEL": "a",
			"ANTHROPIC_MODELS": " b ,a,, c d ,b," + long + ",e/f:g@h.i-j_k",
		}, []string{"a", "b", "e/f:g@h.i-j_k"}, SourceAnthropicAPI},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			creds, err := AnthropicCredentials(c.values)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(creds.Models, c.want) || creds.Model != c.want[0] || creds.Source != c.source {
				t.Fatalf("models %q, default %q, source %q", creds.Models, creds.Model, creds.Source)
			}
			for _, m := range c.want {
				if !creds.Allows(m) {
					t.Fatalf("%q not allowed", m)
				}
			}
			if creds.Allows("") || creds.Allows("z") {
				t.Fatal("allows an unsaved model")
			}
		})
	}

	many := make([]string, 0, 40)
	for i := range 40 {
		many = append(many, "m"+strings.Repeat("x", i))
	}
	creds, err := AnthropicCredentials(map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_MODELS": strings.Join(many, ",")})
	if err != nil || len(creds.Models) != maxSavedModels {
		t.Fatalf("models = %d (%v), want %d", len(creds.Models), err, maxSavedModels)
	}

	openai, err := OpenAICredentials(map[string]string{"OPENAI_API_KEY": "k", "OPENAI_MODELS": "gpt-6.1-mini"})
	if err != nil || !reflect.DeepEqual(openai.Models, []string{DefaultOpenAIModel, "gpt-6.1-mini"}) || openai.Source != "openai" {
		t.Fatalf("openai = %+v, %v", openai, err)
	}
	deepseek, err := DeepSeekCredentials(map[string]string{"DEEPSEEK_API_KEY": "k", "DEEPSEEK_MODEL": "deepseek-pro", "DEEPSEEK_MODELS": "deepseek-flash"})
	if err != nil || !reflect.DeepEqual(deepseek.Models, []string{"deepseek-pro", "deepseek-flash"}) || deepseek.Source != "deepseek" {
		t.Fatalf("deepseek = %+v, %v", deepseek, err)
	}
}
