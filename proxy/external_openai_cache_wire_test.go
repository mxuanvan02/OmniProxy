package proxy

import (
	"encoding/json"
	"strings"
	"testing"
)

func longSystemBody(model string) map[string]interface{} {
	return map[string]interface{}{
		"model": model,
		"messages": []interface{}{
			map[string]interface{}{"role": "system", "content": strings.Repeat("stable instruction text ", 400)},
			map[string]interface{}{"role": "user", "content": "hi"},
		},
	}
}

func TestExternalCacheForBodyGPTGetsPromptCacheKey(t *testing.T) {
	body := longSystemBody("gpt-5.6-sol")
	applyExternalCacheForBody(body, true, 5000)

	if _, ok := body["prompt_cache_key"]; !ok {
		t.Fatal("gpt body must carry prompt_cache_key")
	}
	raw, _ := json.Marshal(body)
	if strings.Contains(string(raw), `"cache_control"`) {
		t.Error("gpt body must not carry cache_control")
	}
}

func TestExternalCacheForBodyClaudeGetsCacheControl(t *testing.T) {
	body := longSystemBody("claude-sonnet-5")
	applyExternalCacheForBody(body, true, 5000)

	if _, ok := body["prompt_cache_key"]; ok {
		t.Error("claude body must not carry prompt_cache_key")
	}
	raw, _ := json.Marshal(body)
	if !strings.Contains(string(raw), `"cache_control"`) {
		t.Error("claude body must carry cache_control")
	}
}

// Unknown family must leave the body byte-identical: guessing a cache protocol
// for a model nobody tested is how a caching feature starts causing 400s.
func TestExternalCacheForBodyUnknownFamilyUntouched(t *testing.T) {
	body := longSystemBody("mystery-model-v1")
	before, _ := json.Marshal(body)
	applyExternalCacheForBody(body, true, 5000)
	after, _ := json.Marshal(body)
	if string(before) != string(after) {
		t.Errorf("unknown family mutated the body:\n before=%s\n after=%s", before, after)
	}
}

// The global switch must be authoritative: when off, nothing is injected even
// for a family that supports it.
func TestExternalCacheForBodySwitchOffIsNoOp(t *testing.T) {
	body := longSystemBody("gpt-5.6-sol")
	before, _ := json.Marshal(body)
	applyExternalCacheForBody(body, false, 5000)
	after, _ := json.Marshal(body)
	if string(before) != string(after) {
		t.Errorf("switch off mutated the body:\n before=%s\n after=%s", before, after)
	}
}

// A body with no messages must not panic and must not gain fields.
func TestExternalCacheForBodyNoMessages(t *testing.T) {
	body := map[string]interface{}{"model": "gpt-5.6-sol"}
	applyExternalCacheForBody(body, true, 5000)
	if _, ok := body["prompt_cache_key"]; ok {
		t.Error("empty body gained a prompt_cache_key")
	}
}

// Below the minimum prefix length the upstream caches nothing, so the key must
// not be sent — it would only create cache-write churn.
func TestExternalCacheForBodyBelowThresholdNoKey(t *testing.T) {
	body := longSystemBody("gpt-5.6-sol")
	applyExternalCacheForBody(body, true, 10)
	if _, ok := body["prompt_cache_key"]; ok {
		t.Error("key injected below threshold")
	}
}

func TestEstimateMessagesTokensGrowsWithContent(t *testing.T) {
	short := []map[string]interface{}{{"role": "system", "content": "hi"}}
	long := []map[string]interface{}{{"role": "system", "content": strings.Repeat("word ", 1000)}}
	if estimateMessagesTokens(short) >= estimateMessagesTokens(long) {
		t.Error("estimate did not grow with content length")
	}
	if estimateMessagesTokens(nil) != 0 {
		t.Error("nil messages must estimate 0")
	}
}
