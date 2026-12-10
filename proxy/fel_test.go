package proxy

import (
	"strings"
	"testing"
)

func TestBuildFELDirectives(t *testing.T) {
	// Western model: English only
	claudeDirectives := BuildFELDirectives("claude-opus-5")
	if !strings.Contains(claudeDirectives, "Execute every requested step completely") {
		t.Fatalf("expected English base directive in claude, got %s", claudeDirectives)
	}
	if strings.Contains(claudeDirectives, "执行协议") {
		t.Fatalf("did not expect Chinese directive in western model claude")
	}

	// Chinese model: Bilingual EN + ZH
	qwenDirectives := BuildFELDirectives("qwen3.8-max")
	if !strings.Contains(qwenDirectives, "Execute every requested step completely") {
		t.Fatalf("expected English base directive in qwen, got %s", qwenDirectives)
	}
	if !strings.Contains(qwenDirectives, "执行协议") || !strings.Contains(qwenDirectives, "完整执行") {
		t.Fatalf("expected Chinese directive in qwen, got %s", qwenDirectives)
	}
}

func TestApplyFELToMessages(t *testing.T) {
	SetFELEnabled(true)

	// Case 1: Existing system prompt
	msgs1 := []map[string]interface{}{
		{"role": "system", "content": "You are a helpful assistant."},
		{"role": "user", "content": "Write a snake game."},
	}
	res1 := ApplyFELToMessages(msgs1, "qwen3.8-max")
	sysContent := res1[0]["content"].(string)
	if !strings.HasPrefix(sysContent, "You are a helpful assistant.") {
		t.Fatalf("expected original system content preserved")
	}
	if !strings.Contains(sysContent, felDirectiveMarker) {
		t.Fatalf("expected felDirectiveMarker in system prompt")
	}

	// Case 2: Idempotency (calling twice does not duplicate)
	res1Repeat := ApplyFELToMessages(res1, "qwen3.8-max")
	if strings.Count(res1Repeat[0]["content"].(string), felDirectiveMarker) != 1 {
		t.Fatalf("expected exactly one marker on repeated application")
	}

	// Case 3: No system prompt exists -> preserve messages without artificial prepending
	msgs2 := []map[string]interface{}{
		{"role": "user", "content": "Hello"},
	}
	res2 := ApplyFELToMessages(msgs2, "claude-sonnet-5")
	if len(res2) != 1 {
		t.Fatalf("expected 1 message (preserved intact), got %d", len(res2))
	}
	if res2[0]["role"] != "user" {
		t.Fatalf("expected role user preserved, got %v", res2[0]["role"])
	}
}
