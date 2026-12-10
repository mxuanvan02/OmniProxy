package proxy

import (
	"encoding/json"
	"testing"
)

func TestIsAntigravityInbound(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/v1internal:loadCodeAssist", true},
		{"/v1internal:onboardUser", true},
		{"/v1internal:fetchAvailableModels", true},
		{"/v1internal:streamGenerateContent", true},
		{"/v1internal:streamGenerateContent?alt=sse", true},
		{"/v1internal:generateContent", true},
		{"/v1beta/models/gemini-2.5-pro:streamGenerateContent", true},
		{"/v1/chat/completions", false},
		{"/v1/messages", false},
		{"/health", false},
	}

	for _, c := range cases {
		got := isAntigravityInbound(c.path)
		if got != c.want {
			t.Errorf("isAntigravityInbound(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}

func TestResolveAntigravityTargetModel(t *testing.T) {
	// 1. Placeholder M0 should resolve to default custom model (qwen3.8-max)
	target, isCustom := resolveAntigravityTargetModel("models/MODEL_PLACEHOLDER_M0")
	if !isCustom {
		t.Fatalf("expected isCustom=true for placeholder M0")
	}
	if target != "qwen3.8-max" {
		t.Errorf("target = %q, want qwen3.8-max", target)
	}

	// 2. Short placeholder M1
	target1, isCustom1 := resolveAntigravityTargetModel("MODEL_PLACEHOLDER_M1")
	if !isCustom1 {
		t.Fatalf("expected isCustom=true for short placeholder M1")
	}
	if target1 != "qwen3.7-plus" {
		t.Errorf("target1 = %q, want qwen3.7-plus", target1)
	}

	// 3. Native Google model -> should return isCustom=false
	targetNative, isCustomNative := resolveAntigravityTargetModel("gemini-3.8-flash")
	if isCustomNative {
		t.Errorf("expected isCustom=false for native model, got target=%q", targetNative)
	}
}

func TestTranslateGeminiToOpenAI(t *testing.T) {
	geminiJSON := `{
		"model": "models/MODEL_PLACEHOLDER_M0",
		"systemInstruction": {
			"role": "system",
			"parts": [{"text": "You are a professional software architect."}]
		},
		"contents": [
			{
				"role": "user",
				"parts": [{"text": "Write a python quicksort."}]
			},
			{
				"role": "model",
				"parts": [
					{"text": "Sure, here is the function call:"},
					{"functionCall": {"name": "view_file", "args": {"path": "/tmp/test.py"}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "view_file", "response": {"content": "file contents"}}}
				]
			}
		],
		"tools": [
			{
				"functionDeclarations": [
					{
						"name": "view_file",
						"description": "Read file from disk",
						"parameters": {
							"type": "object",
							"properties": {
								"path": {"type": "string"}
							}
						}
					}
				]
			}
		]
	}`

	req, targetModel, err := translateGeminiToOpenAI([]byte(geminiJSON))
	if err != nil {
		t.Fatalf("translateGeminiToOpenAI error: %v", err)
	}

	if targetModel != "qwen3.8-max" {
		t.Errorf("targetModel = %q, want qwen3.8-max", targetModel)
	}
	if req.Model != "qwen3.8-max" {
		t.Errorf("req.Model = %q, want qwen3.8-max", req.Model)
	}

	// Check messages
	if len(req.Messages) != 4 {
		t.Fatalf("messages count = %d, want 4", len(req.Messages))
	}

	// 1. System message (FEL should also be applied)
	if req.Messages[0].Role != "system" {
		t.Errorf("message[0] role = %q, want system", req.Messages[0].Role)
	}
	sysContent, ok := req.Messages[0].Content.(string)
	if !ok || len(sysContent) == 0 {
		t.Errorf("expected non-empty string content in system message")
	}

	// 2. User prompt
	if req.Messages[1].Role != "user" || req.Messages[1].Content != "Write a python quicksort." {
		t.Errorf("message[1] = %+v", req.Messages[1])
	}

	// 3. Assistant response with functionCall
	if req.Messages[2].Role != "assistant" {
		t.Errorf("message[2] role = %q, want assistant", req.Messages[2].Role)
	}
	if len(req.Messages[2].ToolCalls) != 1 {
		t.Fatalf("message[2] toolCalls count = %d, want 1", len(req.Messages[2].ToolCalls))
	}
	if req.Messages[2].ToolCalls[0].Function.Name != "view_file" {
		t.Errorf("function name = %q, want view_file", req.Messages[2].ToolCalls[0].Function.Name)
	}

	// 4. Tool response
	if req.Messages[3].Role != "tool" || req.Messages[3].ToolCallID != "call_view_file_1" {
		t.Errorf("message[3] = %+v", req.Messages[3])
	}

	// 5. Tools declaration
	if len(req.Tools) != 1 {
		t.Fatalf("tools count = %d, want 1", len(req.Tools))
	}

	// Check tools serialization
	toolBytes, _ := json.Marshal(req.Tools[0])
	var toolMap map[string]interface{}
	_ = json.Unmarshal(toolBytes, &toolMap)
	if toolMap["type"] != "function" {
		t.Errorf("tool type = %v, want function", toolMap["type"])
	}
}
