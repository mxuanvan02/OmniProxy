package proxy

import (
	"strings"
	"testing"
)

// M256: a turn whose only content is reasoning is blank as far as the user is
// concerned. Marking it as produced output costs the proxy its ability to
// rotate to another account, so the client receives a finished, empty answer —
// the exact shape observed when a model spends its whole budget thinking.
//
// Only two things make a turn count as real output: visible text, or a tool
// call. The one exception is an output-limit stop, where the budget was
// genuinely consumed and re-running the same prompt would truncate again.

func TestReasoningOnlyNonWhitespaceTurnIsBlank(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning_content":"weighing the options"}}]}`,
		``,
		`data: {"choices":[{"finish_reason":"stop"}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	err := parseExternalOpenAISSE(strings.NewReader(sse), &KiroStreamCallback{})
	if err == nil {
		t.Fatal("reasoning-only turn was reported as success, so the caller cannot rotate")
	}
	if !strings.Contains(err.Error(), "blank assistant output") {
		t.Fatalf("error = %v, want a blank-output description", err)
	}
}

func TestReasoningOnlyJSONTurnIsBlank(t *testing.T) {
	body := `{"choices":[{"message":{"content":"","reasoning_content":"weighing the options"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":9}}`

	err := parseExternalOpenAIJSON(strings.NewReader(body), &KiroStreamCallback{})
	if err == nil {
		t.Fatal("reasoning-only JSON turn was reported as success, so the caller cannot rotate")
	}
	if !strings.Contains(err.Error(), "blank assistant output") {
		t.Fatalf("error = %v, want a blank-output description", err)
	}
}

// A turn that hit its output limit while thinking is not a blank turn: the
// budget really was consumed, so retrying the same prompt would truncate again.
// The reasoning still has to reach the client.
func TestReasoningOnlyTurnAtOutputLimitCountsAsOutput(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning_content":"weighing the options"}}]}`,
		``,
		`data: {"choices":[{"finish_reason":"length"}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	var thinking strings.Builder
	err := parseExternalOpenAISSE(strings.NewReader(sse), &KiroStreamCallback{
		OnText: func(chunk string, isThinking bool) {
			if isThinking {
				thinking.WriteString(chunk)
			}
		},
	})
	if err != nil {
		t.Fatalf("output-limit reasoning turn should not be blank: %v", err)
	}
	if got := thinking.String(); got != "weighing the options" {
		t.Fatalf("thinking text = %q, want %q", got, "weighing the options")
	}
}

// Reasoning alongside real content is an ordinary successful turn; the gate
// must not start rejecting turns that do carry an answer.
func TestReasoningPlusVisibleTextStillSucceeds(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning_content":"weighing the options"}}]}`,
		``,
		`data: {"choices":[{"delta":{"content":"the answer"}}]}`,
		``,
		`data: {"choices":[{"finish_reason":"stop"}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	var text strings.Builder
	err := parseExternalOpenAISSE(strings.NewReader(sse), &KiroStreamCallback{
		OnText: func(chunk string, isThinking bool) {
			if !isThinking {
				text.WriteString(chunk)
			}
		},
	})
	if err != nil {
		t.Fatalf("parseExternalOpenAISSE: %v", err)
	}
	if got := text.String(); got != "the answer" {
		t.Fatalf("text = %q, want %q", got, "the answer")
	}
}

// A tool call is real work even when no text accompanies it.
func TestToolCallAloneCountsAsOutput(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"get_time","arguments":"{}"}}]}}]}`,
		``,
		`data: {"choices":[{"finish_reason":"tool_calls"}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	toolCalls := 0
	err := parseExternalOpenAISSE(strings.NewReader(sse), &KiroStreamCallback{
		OnToolUse: func(KiroToolUse) { toolCalls++ },
	})
	if err != nil {
		t.Fatalf("tool-only turn should not be blank: %v", err)
	}
	if toolCalls == 0 {
		t.Fatal("tool call was not delivered")
	}
}
