package proxy

import (
	"path/filepath"
	"strings"
	"testing"

	"omniproxy/config"
)

// These tests exercise the real production path — kiroPayloadToOpenAIRequest is
// what the external OpenAI adapter calls before every upstream request — rather
// than the helper in isolation. A helper that behaves correctly while the call
// site never reaches it is exactly the failure this guards against: no error, no
// effect, and a cache that silently never hits.

func cacheTestPayload(model string) *KiroPayload {
	payload := &KiroPayload{}
	payload.OriginalModel = model
	// A prefix well above the 1024-token minimum, so the threshold gate does
	// not mask the behaviour under test.
	long := strings.Repeat("stable system instruction for the agent ", 300)
	payload.ConversationState.History = []KiroHistoryMessage{
		{UserInputMessage: &KiroUserInputMessage{Content: long}},
		{AssistantResponseMessage: &KiroAssistantResponseMessage{Content: "understood"}},
	}
	payload.ConversationState.CurrentMessage.UserInputMessage.Content = "now do the thing"
	return payload
}

func cacheTestAccount() *config.Account {
	pass := true
	return &config.Account{
		ID:                      "acct-cache-test",
		AuthMethod:              "external_openai",
		CacheControlPassthrough: &pass,
	}
}

func initCacheTestConfig(t *testing.T) {
	t.Helper()
	if err := config.Init(filepath.Join(t.TempDir(), "config.json")); err != nil {
		t.Fatalf("config.Init: %v", err)
	}
	t.Cleanup(func() { _ = config.UpdatePromptCacheFamilyAware(false) })
}

// With the flag ON, a GPT request must leave the adapter carrying a
// prompt_cache_key on the body — the field OpenAI-family upstreams actually read.
func TestProductionPathGPTGetsPromptCacheKeyWhenFlagOn(t *testing.T) {
	initCacheTestConfig(t)
	if err := config.UpdatePromptCacheFamilyAware(true); err != nil {
		t.Fatalf("UpdatePromptCacheFamilyAware: %v", err)
	}

	body, err := kiroPayloadToOpenAIRequest(cacheTestPayload("gpt-5.6-sol"), cacheTestAccount())
	if err != nil {
		t.Fatalf("kiroPayloadToOpenAIRequest: %v", err)
	}

	key, ok := body["prompt_cache_key"]
	if !ok {
		t.Fatal("gpt request body has no prompt_cache_key")
	}
	if s, _ := key.(string); s == "" {
		t.Error("prompt_cache_key is empty")
	}
}

// A Claude request must carry cache_control on its messages and must NOT carry a
// prompt_cache_key: Anthropic ignores that field, so sending it would be a
// silent no-op masquerading as working cache configuration.
func TestProductionPathClaudeGetsCacheControlNoKey(t *testing.T) {
	initCacheTestConfig(t)
	if err := config.UpdatePromptCacheFamilyAware(true); err != nil {
		t.Fatalf("UpdatePromptCacheFamilyAware: %v", err)
	}

	body, err := kiroPayloadToOpenAIRequest(cacheTestPayload("claude-sonnet-5"), cacheTestAccount())
	if err != nil {
		t.Fatalf("kiroPayloadToOpenAIRequest: %v", err)
	}

	if _, ok := body["prompt_cache_key"]; ok {
		t.Error("claude request body must not carry prompt_cache_key")
	}
	msgs, _ := body["messages"].([]map[string]interface{})
	if len(msgs) == 0 {
		if generic, ok := body["messages"].([]interface{}); ok {
			for _, m := range generic {
				if mm, ok := m.(map[string]interface{}); ok {
					msgs = append(msgs, mm)
				}
			}
		}
	}
	if len(msgs) == 0 {
		t.Fatal("no messages in body")
	}
	found := false
	for _, m := range msgs {
		if _, ok := m["cache_control"]; ok {
			found = true
			break
		}
	}
	if !found {
		t.Error("claude request has no cache_control breakpoint")
	}
}

// With the flag OFF the adapter must behave exactly as it did before this
// feature: Anthropic-style breakpoints regardless of family, no key. An upgrade
// must not change wire traffic until an operator opts in.
func TestProductionPathFlagOffKeepsLegacyBehaviour(t *testing.T) {
	initCacheTestConfig(t)
	if err := config.UpdatePromptCacheFamilyAware(false); err != nil {
		t.Fatalf("UpdatePromptCacheFamilyAware: %v", err)
	}

	body, err := kiroPayloadToOpenAIRequest(cacheTestPayload("gpt-5.6-sol"), cacheTestAccount())
	if err != nil {
		t.Fatalf("kiroPayloadToOpenAIRequest: %v", err)
	}

	if _, ok := body["prompt_cache_key"]; ok {
		t.Error("legacy path must not add prompt_cache_key")
	}
}

// An account with passthrough explicitly disabled must get nothing injected,
// whatever the global family-aware flag says: the per-account override is the
// canary control and has to win.
func TestProductionPathAccountOptOutWins(t *testing.T) {
	initCacheTestConfig(t)
	if err := config.UpdatePromptCacheFamilyAware(true); err != nil {
		t.Fatalf("UpdatePromptCacheFamilyAware: %v", err)
	}

	account := cacheTestAccount()
	off := false
	account.CacheControlPassthrough = &off

	body, err := kiroPayloadToOpenAIRequest(cacheTestPayload("gpt-5.6-sol"), account)
	if err != nil {
		t.Fatalf("kiroPayloadToOpenAIRequest: %v", err)
	}
	if _, ok := body["prompt_cache_key"]; ok {
		t.Error("account opted out but a prompt_cache_key was still injected")
	}
}
