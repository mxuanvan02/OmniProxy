package proxy

import (
	"strings"
	"testing"
)

// The production call site builds msgs as []map[string]interface{}
// (external_openai.go:407), not []interface{}. A body-level helper that only
// understands the post-unmarshal shape would pass its own tests and silently do
// nothing on the real path, so this entry point is tested against the exact
// type the caller holds.
func msgsForTest(model string) []map[string]interface{} {
	return []map[string]interface{}{
		{"role": "system", "content": strings.Repeat("stable instruction ", 400)},
		{"role": "user", "content": "hi"},
	}
}

func TestApplyCacheForMessagesClaudeReturnsNoKey(t *testing.T) {
	msgs := msgsForTest("claude-sonnet-5")
	key := applyExternalCacheForMessages(msgs, "claude-sonnet-5", true, 5000)
	if key != "" {
		t.Errorf("claude returned key %q, want empty", key)
	}
	if _, ok := msgs[0]["cache_control"]; !ok {
		t.Error("claude system message must carry cache_control")
	}
}

func TestApplyCacheForMessagesGPTReturnsKeyNoBreakpoints(t *testing.T) {
	msgs := msgsForTest("gpt-5.6-sol")
	key := applyExternalCacheForMessages(msgs, "gpt-5.6-sol", true, 5000)
	if key == "" {
		t.Fatal("gpt must return a prompt_cache_key")
	}
	for i, m := range msgs {
		if _, ok := m["cache_control"]; ok {
			t.Errorf("msg %d must not carry cache_control on gpt", i)
		}
	}
}

func TestApplyCacheForMessagesUnknownFamilyNoKeyNoMutation(t *testing.T) {
	msgs := msgsForTest("mystery-model")
	key := applyExternalCacheForMessages(msgs, "mystery-model", true, 5000)
	if key != "" {
		t.Errorf("unknown family returned key %q", key)
	}
	for i, m := range msgs {
		if _, ok := m["cache_control"]; ok {
			t.Errorf("msg %d mutated for unknown family", i)
		}
	}
}

func TestApplyCacheForMessagesDisabledIsNoOp(t *testing.T) {
	msgs := msgsForTest("claude-sonnet-5")
	if key := applyExternalCacheForMessages(msgs, "claude-sonnet-5", false, 5000); key != "" {
		t.Errorf("disabled returned key %q", key)
	}
	for i, m := range msgs {
		if _, ok := m["cache_control"]; ok {
			t.Errorf("msg %d mutated while disabled", i)
		}
	}
}

func TestApplyCacheForMessagesEmptyListSafe(t *testing.T) {
	if key := applyExternalCacheForMessages(nil, "gpt-5.6-sol", true, 5000); key != "" {
		t.Errorf("nil list returned key %q", key)
	}
}

// The prefix-anchored families get neither a key nor a mutation, but must not be
// treated as unknown either — the distinction matters if a family later gains a
// documented field.
func TestApplyCacheForMessagesPrefixAnchorFamilyNoOp(t *testing.T) {
	for _, model := range []string{"kimi-k3", "deepseek-v4-pro", "glm-5.3", "qwen3.8-max"} {
		msgs := msgsForTest(model)
		if key := applyExternalCacheForMessages(msgs, model, true, 5000); key != "" {
			t.Errorf("%s returned key %q, want empty", model, key)
		}
		for i, m := range msgs {
			if _, ok := m["cache_control"]; ok {
				t.Errorf("%s msg %d mutated", model, i)
			}
		}
	}
}
