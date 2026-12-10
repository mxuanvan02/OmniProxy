package proxy

import (
	"testing"
)

func TestSmartPromptCaching(t *testing.T) {
	// 1. Test Anthropic/GLM/MiniMax cache_control injection
	body := map[string]interface{}{
		"model": "MiniMax-M3",
		"messages": []map[string]interface{}{
			{"role": "system", "content": "You are an assistant."},
			{"role": "user", "content": "Query 1"},
			{"role": "assistant", "content": "Answer 1"},
			{"role": "user", "content": "Query 2"},
		},
		"tools": []interface{}{
			map[string]interface{}{"type": "function", "name": "tool1"},
			map[string]interface{}{"type": "function", "name": "tool2"},
		},
	}

	ApplySmartPromptCaching(body, "MiniMax-M3", "session-12345")

	// Check system cache control
	msgs := body["messages"].([]map[string]interface{})
	if _, ok := msgs[0]["cache_control"]; !ok {
		t.Fatalf("expected cache_control on system prompt")
	}

	// Check tool cache control on last tool
	tools := body["tools"].([]interface{})
	lastTool := tools[len(tools)-1].(map[string]interface{})
	if _, ok := lastTool["cache_control"]; !ok {
		t.Fatalf("expected cache_control on last tool")
	}

	// 2. Test OpenAI/Kimi prompt_cache_key injection
	bodyOpenAI := map[string]interface{}{
		"model": "gpt-5.6-sol",
		"messages": []map[string]interface{}{
			{"role": "user", "content": "Hello"},
		},
	}
	ApplySmartPromptCaching(bodyOpenAI, "gpt-5.6-sol", "cache-stable-hash-xyz")
	if key, ok := bodyOpenAI["prompt_cache_key"].(string); !ok || key != "cache-stable-hash-xyz" {
		t.Fatalf("expected prompt_cache_key 'cache-stable-hash-xyz', got %v", bodyOpenAI["prompt_cache_key"])
	}
}
