package proxy

import "testing"

func TestCacheStrategyForFamily(t *testing.T) {
	if s := cacheStrategyForFamily(familyAnthropic); s.Mode != cacheModeBreakpoints {
		t.Errorf("anthropic mode = %q, want %q", s.Mode, cacheModeBreakpoints)
	}
	if s := cacheStrategyForFamily(familyOpenAI); s.Mode != cacheModePromptCacheKey {
		t.Errorf("openai mode = %q, want %q", s.Mode, cacheModePromptCacheKey)
	}
	// These families anchor the static prefix themselves. Sending them an
	// unknown field is at best ignored and at worst a 400, so the injector must
	// stay off the wire entirely.
	for _, fam := range []string{
		familyKimi, familyDeepSeek, familyGemini,
		familyZhipu, familyQwen, familyMiniMax, familyXAI,
	} {
		if s := cacheStrategyForFamily(fam); s.Mode != cacheModePrefixAnchor {
			t.Errorf("%s mode = %q, want %q", fam, s.Mode, cacheModePrefixAnchor)
		}
	}
	// Unknown must be a no-op. Guessing a protocol for an unrecognised model is
	// how a cache "feature" starts breaking requests.
	if s := cacheStrategyForFamily(familyUnknown); s.Mode != cacheModeNone {
		t.Errorf("unknown mode = %q, want %q", s.Mode, cacheModeNone)
	}
	if s := cacheStrategyForFamily("not-a-family"); s.Mode != cacheModeNone {
		t.Errorf("unrecognised family mode = %q, want %q", s.Mode, cacheModeNone)
	}
}

func TestCacheStrategyAnthropicBreakpoints(t *testing.T) {
	s := cacheStrategyForFamily(familyAnthropic)
	// Anthropic documents a hard limit of 4 cache_control blocks per request.
	// Exceeding it is an error, not a silent truncation.
	if s.MaxBreakpoints != 4 {
		t.Errorf("MaxBreakpoints = %d, want 4", s.MaxBreakpoints)
	}
	// Below the documented minimum prefix length Anthropic caches nothing and
	// returns no error, so a breakpoint there only pollutes the hit statistics.
	if s.MinCacheableTokens <= 0 {
		t.Error("MinCacheableTokens must be set")
	}
}

func TestCacheStrategyNonBreakpointFamiliesHaveNoBreakpoints(t *testing.T) {
	for _, fam := range []string{
		familyOpenAI, familyKimi, familyDeepSeek, familyGemini,
		familyZhipu, familyQwen, familyMiniMax, familyXAI, familyUnknown,
	} {
		if s := cacheStrategyForFamily(fam); s.MaxBreakpoints != 0 {
			t.Errorf("%s MaxBreakpoints = %d, want 0", fam, s.MaxBreakpoints)
		}
	}
}
