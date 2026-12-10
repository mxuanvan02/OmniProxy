package proxy

import "testing"

func anthropicMsgs() []map[string]interface{} {
	return []map[string]interface{}{
		{"role": "system", "content": "a stable system prompt"},
		{"role": "user", "content": "turn one"},
		{"role": "assistant", "content": "reply one"},
		{"role": "user", "content": "turn two"},
	}
}

func TestApplyCacheStrategyAnthropicAttachesBreakpoints(t *testing.T) {
	msgs := anthropicMsgs()
	if key := applyCacheStrategy(msgs, cacheStrategyForFamily(familyAnthropic), 5000); key != "" {
		t.Errorf("anthropic returned key %q, want empty", key)
	}
	if _, ok := msgs[0]["cache_control"]; !ok {
		t.Error("system message must carry cache_control")
	}
}

// Below the documented minimum Anthropic caches nothing and returns no error.
// A breakpoint there is pure noise in the hit statistics, so the injector must
// leave the messages untouched.
func TestApplyCacheStrategyBelowThresholdIsNoOp(t *testing.T) {
	msgs := anthropicMsgs()
	applyCacheStrategy(msgs, cacheStrategyForFamily(familyAnthropic), 100)
	for i, m := range msgs {
		if _, ok := m["cache_control"]; ok {
			t.Errorf("msg %d got cache_control below threshold", i)
		}
	}
}

func TestApplyCacheStrategyRespectsMaxBreakpoints(t *testing.T) {
	msgs := anthropicMsgs()
	applyCacheStrategy(msgs, cacheStrategyForFamily(familyAnthropic), 5000)
	count := 0
	for _, m := range msgs {
		if _, ok := m["cache_control"]; ok {
			count++
		}
	}
	if count > 4 {
		t.Errorf("attached %d breakpoints, Anthropic allows at most 4", count)
	}
	if count == 0 {
		t.Error("attached no breakpoints above threshold")
	}
}

// OpenAI family: a prompt_cache_key is returned, and no cache_control is
// written onto the messages — OpenAI ignores that field, so writing it would
// be a silent no-op that looks like it works.
func TestApplyCacheStrategyOpenAIReturnsKeyNoBreakpoints(t *testing.T) {
	msgs := []map[string]interface{}{
		{"role": "system", "content": "a long stable system prompt"},
		{"role": "user", "content": "hi"},
	}
	key := applyCacheStrategy(msgs, cacheStrategyForFamily(familyOpenAI), 5000)
	if key == "" {
		t.Fatal("openai family must return a prompt_cache_key")
	}
	if len(key) < 16 {
		t.Errorf("key too short to be a hash: %q", key)
	}
	for i, m := range msgs {
		if _, ok := m["cache_control"]; ok {
			t.Errorf("msg %d must not carry cache_control on openai family", i)
		}
	}
}

func TestApplyCacheStrategyOpenAIBelowThresholdNoKey(t *testing.T) {
	msgs := []map[string]interface{}{
		{"role": "system", "content": "short"},
		{"role": "user", "content": "hi"},
	}
	if key := applyCacheStrategy(msgs, cacheStrategyForFamily(familyOpenAI), 10); key != "" {
		t.Errorf("key %q returned below threshold", key)
	}
}

// Determinism is the whole point: a key that changes between identical requests
// can never produce a cache hit.
func TestPromptCacheKeyDeterministic(t *testing.T) {
	s := cacheStrategyForFamily(familyOpenAI)
	k1 := applyCacheStrategy([]map[string]interface{}{{"role": "system", "content": "same"}}, s, 5000)
	k2 := applyCacheStrategy([]map[string]interface{}{{"role": "system", "content": "same"}}, s, 5000)
	if k1 != k2 {
		t.Errorf("key not deterministic: %q vs %q", k1, k2)
	}
}

// Different stable prefixes must produce different keys, otherwise two sessions
// share a cache entry they do not actually share content for.
func TestPromptCacheKeyDiffersByPrefix(t *testing.T) {
	s := cacheStrategyForFamily(familyOpenAI)
	k1 := applyCacheStrategy([]map[string]interface{}{{"role": "system", "content": "prefix A"}}, s, 5000)
	k2 := applyCacheStrategy([]map[string]interface{}{{"role": "system", "content": "prefix B"}}, s, 5000)
	if k1 == k2 {
		t.Error("different prefixes produced the same key")
	}
}

// The current user turn must not participate in the key: it changes every
// request, which would defeat caching entirely.
func TestPromptCacheKeyIgnoresCurrentTurn(t *testing.T) {
	s := cacheStrategyForFamily(familyOpenAI)
	k1 := applyCacheStrategy([]map[string]interface{}{
		{"role": "system", "content": "stable"},
		{"role": "user", "content": "question one"},
	}, s, 5000)
	k2 := applyCacheStrategy([]map[string]interface{}{
		{"role": "system", "content": "stable"},
		{"role": "user", "content": "a completely different question"},
	}, s, 5000)
	if k1 != k2 {
		t.Errorf("current turn leaked into the key: %q vs %q", k1, k2)
	}
}

func TestApplyCacheStrategyUnknownIsNoOp(t *testing.T) {
	msgs := []map[string]interface{}{{"role": "system", "content": "s"}}
	if key := applyCacheStrategy(msgs, cacheStrategyForFamily(familyUnknown), 99999); key != "" {
		t.Errorf("unknown family returned key %q, want empty", key)
	}
	if _, ok := msgs[0]["cache_control"]; ok {
		t.Error("unknown family must not mutate messages")
	}
}

func TestApplyCacheStrategyPrefixAnchorIsNoOp(t *testing.T) {
	msgs := []map[string]interface{}{{"role": "system", "content": "s"}, {"role": "user", "content": "u"}}
	key := applyCacheStrategy(msgs, cacheStrategyForFamily(familyKimi), 99999)
	if key != "" {
		t.Errorf("prefix_anchor returned key %q, want empty", key)
	}
	for i, m := range msgs {
		if _, ok := m["cache_control"]; ok {
			t.Errorf("msg %d mutated on prefix_anchor family", i)
		}
	}
}
