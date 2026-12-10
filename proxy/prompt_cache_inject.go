package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// applyCacheStrategy executes one family's cache plan against a message list.
//
// It returns the prompt_cache_key a caller should place on the request body for
// families that take one, and an empty string otherwise. For Anthropic-family
// requests it mutates msgs in place with cache_control blocks; for the
// prefix-anchored families and for unknown models it touches nothing at all.
//
// The split exists because the two mechanisms are not interchangeable.
// cache_control on an OpenAI request is ignored, and prompt_cache_key on an
// Anthropic request is ignored; either mistake produces a cache that never hits
// while the code looks correct.
func applyCacheStrategy(msgs []map[string]interface{}, s cacheStrategy, estimatedTokens int) string {
	switch s.Mode {
	case cacheModeBreakpoints:
		// Below the documented minimum the upstream caches nothing and returns
		// no error. Attaching a breakpoint there would inflate the reported
		// cache-create numbers without ever producing a hit.
		if estimatedTokens < s.MinCacheableTokens {
			return ""
		}
		applyCacheControlBreakpoints(msgs, s.MaxBreakpoints)
		return ""

	case cacheModePromptCacheKey:
		if estimatedTokens < s.MinCacheableTokens {
			return ""
		}
		return promptCacheKeyForMessages(msgs)

	case cacheModePrefixAnchor:
		// These families anchor the static prefix themselves. There is no
		// documented request field to attach, and an unknown parameter is at
		// best ignored and at worst a 400.
		return ""

	default:
		return ""
	}
}

// applyCacheControlBreakpoints attaches up to max cache_control blocks at the
// stable prefix boundaries: the system message, the history tail, and the
// current turn.
//
// The cap comes from the strategy rather than a local constant because
// Anthropic treats exceeding 4 blocks as an error, not a silent truncation.
func applyCacheControlBreakpoints(msgs []map[string]interface{}, max int) {
	if max <= 0 || len(msgs) == 0 {
		return
	}
	cc := map[string]interface{}{"type": "ephemeral"}
	used := 0

	// 1) The system message — the most stable and highest-value prefix.
	for _, m := range msgs {
		if role, _ := m["role"].(string); role == "system" {
			m["cache_control"] = cc
			used++
			break
		}
	}

	// 2) The last history message before the current turn.
	if used < max && len(msgs) >= 3 {
		idx := len(msgs) - 2
		if role, _ := msgs[idx]["role"].(string); role != "system" {
			msgs[idx]["cache_control"] = cc
			used++
		}
	}

	// 3) The current turn, closing the stable prefix without touching interior
	// history messages.
	if used < max && len(msgs) >= 3 {
		idx := len(msgs) - 1
		if role, _ := msgs[idx]["role"].(string); role == "user" {
			msgs[idx]["cache_control"] = cc
		}
	}
}

// promptCacheKeyForMessages derives a stable key from the static prefix only.
//
// The current user turn is excluded on purpose: it changes on every request, so
// including it would change the key every time and defeat the cache completely.
// Only a trailing *user* message is dropped, though — a trailing system message
// is a static prefix and must participate, otherwise a system-only prompt hashes
// to nothing and every such request shares one empty key. Only role and text
// participate; image payloads and tool schemas are deliberately left out so a
// re-encoded image does not silently produce a new key.
func promptCacheKeyForMessages(msgs []map[string]interface{}) string {
	if len(msgs) == 0 {
		return ""
	}
	last := len(msgs) - 1
	dropLast := false
	if role, _ := msgs[last]["role"].(string); role == "user" {
		dropLast = true
	}

	var sb strings.Builder
	for i, m := range msgs {
		if dropLast && i == last {
			break
		}
		role, _ := m["role"].(string)
		sb.WriteString(role)
		sb.WriteByte('\x1f')
		switch c := m["content"].(type) {
		case string:
			sb.WriteString(c)
		case []interface{}:
			for _, part := range c {
				pm, ok := part.(map[string]interface{})
				if !ok {
					continue
				}
				if txt, ok := pm["text"].(string); ok {
					sb.WriteString(txt)
				}
			}
		}
		sb.WriteByte('\x1e')
	}
	if sb.Len() == 0 {
		return ""
	}

	sum := sha256.Sum256([]byte(sb.String()))
	return hex.EncodeToString(sum[:16])
}
