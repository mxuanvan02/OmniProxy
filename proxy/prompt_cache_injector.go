package proxy

import (
	"strings"
)

// Smart Prompt Caching Auto-Injector — Native Port
//
// Automatically injects cache breakpoints and cache keys based on model family
// conventions (2026 specs):
//   1. Anthropic, GLM, MiniMax: 3-stage cache_control: {"type": "ephemeral"}
//      breakpoints (System prompt, Tool definitions, Conversation history tail).
//   2. OpenAI (GPT-5/6, modern /responses) & Kimi (K3*): prompt_cache_key propagation.
//   3. DeepSeek & Qwen: Stable prefix alignment.

// SupportsCacheControl returns true if the model family supports Anthropic-style cache_control.
func SupportsCacheControl(model string) bool {
	lower := strings.ToLower(model)
	return strings.Contains(lower, "claude") ||
		strings.Contains(lower, "opus") ||
		strings.Contains(lower, "sonnet") ||
		strings.Contains(lower, "haiku") ||
		strings.Contains(lower, "glm") ||
		strings.Contains(lower, "minimax") ||
		strings.Contains(lower, "m3")
}

// SupportsPromptCacheKey returns true if the provider/model accepts OpenAI-style prompt_cache_key.
func SupportsPromptCacheKey(model string) bool {
	lower := strings.ToLower(model)
	return strings.Contains(lower, "gpt") ||
		strings.Contains(lower, "codex") ||
		strings.Contains(lower, "kimi") ||
		strings.Contains(lower, "moonshot")
}

// ApplySmartPromptCaching inspects and injects optimal prompt caching attributes into the request payload.
func ApplySmartPromptCaching(body map[string]interface{}, model string, cacheKey string) {
	if body == nil {
		return
	}

	// 1) For Anthropic / GLM / MiniMax: inject cache_control breakpoints
	if SupportsCacheControl(model) {
		msgs, ok := body["messages"].([]map[string]interface{})
		if ok && len(msgs) > 0 {
			applySmartCacheControl(msgs, body)
		}
	}

	// 2) For OpenAI / Kimi: propagate prompt_cache_key if a stable cache key is available
	if SupportsPromptCacheKey(model) && cacheKey != "" {
		if _, exists := body["prompt_cache_key"]; !exists {
			body["prompt_cache_key"] = cacheKey
		}
	}
}

// applySmartCacheControl attaches ephemeral cache_control breakpoints at key stability boundaries:
//   - System message (most stable, highest value)
//   - Last tool definition (if tools exist, keeps tool schema definitions 100% warm)
//   - Conversation history tail (second-to-last turn)
func applySmartCacheControl(msgs []map[string]interface{}, body map[string]interface{}) {
	const maxBreakpoints = 4
	breakpoints := 0
	cacheControl := map[string]interface{}{"type": "ephemeral"}

	// 1. Tool definitions cache boundary
	if tools, ok := body["tools"].([]interface{}); ok && len(tools) > 0 && breakpoints < maxBreakpoints {
		if lastTool, ok := tools[len(tools)-1].(map[string]interface{}); ok {
			if _, hasCache := lastTool["cache_control"]; !hasCache {
				lastTool["cache_control"] = cacheControl
				breakpoints++
			}
		}
	}

	// 2. System message breakpoint
	if breakpoints < maxBreakpoints {
		for _, m := range msgs {
			if role, _ := m["role"].(string); role == "system" {
				if _, hasCache := m["cache_control"]; !hasCache {
					m["cache_control"] = cacheControl
					breakpoints++
					break
				}
			}
		}
	}

	// 3. Last message before the current turn (history tail)
	if breakpoints < maxBreakpoints && len(msgs) >= 3 {
		lastHistoryIdx := len(msgs) - 2
		if role, _ := msgs[lastHistoryIdx]["role"].(string); role != "system" {
			if _, hasCache := msgs[lastHistoryIdx]["cache_control"]; !hasCache {
				msgs[lastHistoryIdx]["cache_control"] = cacheControl
				breakpoints++
			}
		}
	}

	// 4. Current user turn
	if breakpoints < maxBreakpoints && len(msgs) >= 3 {
		currentIdx := len(msgs) - 1
		if role, _ := msgs[currentIdx]["role"].(string); role == "user" {
			if _, hasCache := msgs[currentIdx]["cache_control"]; !hasCache {
				msgs[currentIdx]["cache_control"] = cacheControl
				breakpoints++
			}
		}
	}
}
