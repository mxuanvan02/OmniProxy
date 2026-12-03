package proxy

import "strings"

// Model families as they matter to prompt caching. The name is the family, not
// the vendor's product line: what the injector needs to know is which cache
// protocol the upstream speaks, and that does not change between two releases
// of the same family.
const (
	familyAnthropic = "anthropic"
	familyOpenAI    = "openai"
	familyGemini    = "gemini"
	familyKimi      = "kimi"
	familyDeepSeek  = "deepseek"
	familyZhipu     = "zhipu"
	familyQwen      = "qwen"
	familyMiniMax   = "minimax"
	familyXAI       = "xai"
	familyUnknown   = "unknown"
)

// detectModelFamily maps a model id onto the prompt-caching protocol its family
// speaks.
//
// Cache breakpoint syntax is not portable. Anthropic reads cache_control
// blocks on individual messages, OpenAI reads a single prompt_cache_key string
// on the request body, and the Chinese families anchor a static prefix their
// own way. Sending the wrong one is not an error upstream — it is silently
// ignored — so a family-blind injector looks like it works while saving
// nothing. That is the bug this function exists to make impossible.
//
// Matching uses the last path segment so a provider prefix ("codex/gpt-5.6-sol")
// does not change the answer; the prefix is stripped on some paths and not
// others, and the family must not depend on which one the request came through.
func detectModelFamily(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return familyUnknown
	}
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = strings.TrimSpace(m[i+1:])
	}
	if m == "" {
		return familyUnknown
	}

	switch {
	case strings.HasPrefix(m, "claude"):
		return familyAnthropic
	case strings.HasPrefix(m, "gpt-"),
		strings.HasPrefix(m, "gpt5"),
		strings.HasPrefix(m, "gpt6"),
		strings.HasPrefix(m, "o1"),
		strings.HasPrefix(m, "o3"),
		strings.HasPrefix(m, "o4"):
		return familyOpenAI
	case strings.HasPrefix(m, "gemini"):
		return familyGemini
	case strings.HasPrefix(m, "kimi"):
		return familyKimi
	case strings.HasPrefix(m, "deepseek"):
		return familyDeepSeek
	case strings.HasPrefix(m, "glm"):
		return familyZhipu
	case strings.HasPrefix(m, "qwen"):
		return familyQwen
	case strings.HasPrefix(m, "minimax"):
		return familyMiniMax
	case strings.HasPrefix(m, "grok"):
		return familyXAI
	}
	return familyUnknown
}
