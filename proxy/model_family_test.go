package proxy

import "testing"

func TestDetectModelFamily(t *testing.T) {
	cases := map[string]string{
		"claude-sonnet-5":          "anthropic",
		"claude-opus-4-6-thinking": "anthropic",
		"gpt-5.6-sol":              "openai",
		"gpt-6.1":                  "openai",
		"gemini-4-argon":           "gemini",
		"kimi-k3":                  "kimi",
		"kimi-k2.7-code":           "kimi",
		"deepseek-v4-pro":          "deepseek",
		"glm-5.3":                  "zhipu",
		"qwen3.8-max":              "qwen",
		"minimax-m3":               "minimax",
		"grok-4.2":                 "xai",
		"some-unknown-model":       "unknown",
		"":                         "unknown",
	}
	for model, want := range cases {
		if got := detectModelFamily(model); got != want {
			t.Errorf("detectModelFamily(%q) = %q, want %q", model, got, want)
		}
	}
}

// Family must survive a provider prefix: req.Model is stripped in
// handleOpenAIChat, but not every path does that before reaching the cache
// injector.
func TestDetectModelFamilyWithProviderPrefix(t *testing.T) {
	if got := detectModelFamily("codex/gpt-5.6-sol"); got != "openai" {
		t.Errorf("prefixed gpt = %q, want openai", got)
	}
	if got := detectModelFamily("antigravity/claude-sonnet-4-6"); got != "anthropic" {
		t.Errorf("prefixed claude = %q, want anthropic", got)
	}
	if got := detectModelFamily("  Claude-Sonnet-5  "); got != "anthropic" {
		t.Errorf("case/space normalisation failed: %q", got)
	}
}
